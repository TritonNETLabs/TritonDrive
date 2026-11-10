package nfsv3

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"

	xdr2 "github.com/rasky/go-xdr/xdr2"
	"github.com/willscott/go-nfs-client/nfs/rpc"
	"github.com/willscott/go-nfs-client/nfs/xdr"
)

var (
	// ErrInputInvalid is returned when input cannot be parsed
	ErrInputInvalid = errors.New("invalid input")
	// ErrAlreadySent is returned when writing a header/status multiple times
	ErrAlreadySent = errors.New("response already started")
)

// ResponseCode is a combination of accept_stat and reject_stat.
type ResponseCode uint32

// ResponseCode Codes
const (
	ResponseCodeSuccess ResponseCode = iota
	ResponseCodeProgUnavailable
	ResponseCodeProcUnavailable
	ResponseCodeGarbageArgs
	ResponseCodeSystemErr
	ResponseCodeRPCMismatch
	ResponseCodeAuthError
)

// TritonDrive: a connection's NFS requests are handled at once (ADR-0055).
var (
	// maxInflight bounds the NFS requests a connection has being handled;
	// past it, the connection is not read until one ends. A variable for
	// the tests.
	maxInflight = 128
	// writeTimeout bounds how long one reply may take to send to a client
	// that is not reading: then the connection closes.
	writeTimeout = 2 * time.Minute
)

type conn struct {
	*Server
	writeSerializer chan []byte
	net.Conn
	cancel   context.CancelFunc
	inflight chan struct{}
}

func (c *conn) serve(ctx context.Context) {
	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.cancel = cancel
	// TritonDrive: requests know where they came from, and the connection
	// closes with the server.
	if addr, err := netip.ParseAddrPort(c.Conn.RemoteAddr().String()); err == nil {
		connCtx = context.WithValue(connCtx, clientAddrKey{}, addr.Addr().Unmap())
	}
	go func() {
		<-connCtx.Done()
		c.Close()
	}()
	c.writeSerializer = make(chan []byte, 1)
	c.inflight = make(chan struct{}, maxInflight)
	go c.serializeWrites(connCtx)

	bio := bufio.NewReaderSize(c.Conn, 64<<10)
	for {
		w, err := c.readRequestHeader(connCtx, bio)
		if err != nil {
			// Clean close, or a request we will not read: either way the
			// connection is done.
			c.Close()
			return
		}
		Log.Tracef("request: %v", w.req)
		// TritonDrive: NFS requests are handled at once, and each is
		// answered as it ends; the client matches replies to calls by
		// xid. MOUNT, the lock manager and the status monitor are handled
		// one at a time, in order: a client may send the lock manager a
		// lock and its unlock without waiting for either (ADR-0055).
		if w.req.Header.Prog != nfsServiceID {
			ok := c.respond(connCtx, w)
			w.release()
			if !ok {
				return
			}
			continue
		}
		select {
		case c.inflight <- struct{}{}:
		case <-connCtx.Done():
			w.release()
			return
		}
		// The connection's own count in Track keeps this from racing
		// with a wait for it.
		c.track(1)
		go func() {
			defer c.track(-1)
			defer func() { <-c.inflight }()
			defer w.release()
			c.respond(connCtx, w)
		}()
	}
}

// respond handles a request and queues its reply. On a failure to read or
// answer the request, it closes the connection and reports false.
func (c *conn) respond(ctx context.Context, w *response) bool {
	err := c.handle(ctx, w)
	if err == nil {
		err = w.finish(ctx)
	}
	if err != nil {
		if ctx.Err() == nil {
			Log.Errorf("%v: %v", w.req, err)
		}
		c.Close()
		return false
	}
	return true
}

func (c *conn) serializeWrites(ctx context.Context) {
	// TritonDrive: a reply that cannot be sent ends the connection, and
	// with it the requests waiting to queue theirs; upstream left them
	// waiting.
	defer func() {
		c.cancel()
		c.Close()
	}()
	// todo: maybe don't need the extra buffer
	writer := bufio.NewWriter(c.Conn)
	var fragmentBuf [4]byte
	var fragmentInt uint32
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-c.writeSerializer:
			if !ok {
				return
			}
			c.Conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			// prepend the fragmentation header
			fragmentInt = uint32(len(msg))
			fragmentInt |= (1 << 31)
			binary.BigEndian.PutUint32(fragmentBuf[:], fragmentInt)
			n, err := writer.Write(fragmentBuf[:])
			if n < 4 || err != nil {
				return
			}
			n, err = writer.Write(msg)
			if err != nil {
				return
			}
			if n < len(msg) { // TritonDrive: was a panic; bufio cannot get here without an error
				return
			}
			if err = writer.Flush(); err != nil {
				return
			}
		}
	}
}

// call runs a procedure's handler. TritonDrive: a panic in one request
// fails that request, not the whole server.
func (c *conn) call(ctx context.Context, handler HandleFunc, w *response) (err error) {
	defer func() {
		if r := recover(); r != nil {
			Log.Errorf("panic handling %v: %v", w.req, r)
			err = &NFSStatusError{NFSStatusServerFault, fmt.Errorf("panic: %v", r)}
		}
	}()
	return tryAgain(handler(ctx, w, c.Server.Handler))
}

// tryAgain answers an error that wraps EAGAIN with JUKEBOX, "try again
// later", whatever status the procedure chose: clients wait and retry
// (RFC 1813, section 2.6). TritonDrive: for shares whose clients wait
// while their volume is locked (ADR-0046).
func tryAgain(err error) error {
	if err == nil || !errors.Is(err, syscall.EAGAIN) {
		return err
	}
	var wrapped error = err
	if se, ok := err.(*NFSStatusError); ok {
		wrapped = se.WrappedErr
	}
	return &NFSStatusError{NFSStatusJukebox, wrapped}
}

// Handle a request. errors from this method indicate a failure to read or
// write on the network stream, and trigger a disconnection of the connection.
func (c *conn) handle(ctx context.Context, w *response) error {
	// TritonDrive: other programs on the port (Server.Programs).
	if p := c.Server.Programs[w.req.Header.Prog]; p != nil {
		args, err := io.ReadAll(w.req.Body)
		if err != nil {
			return err
		}
		if cred, ok := unixCred(w.req.Header.Cred); ok {
			ctx = context.WithValue(ctx, credKey{}, cred)
		}
		stat, reply := p(ctx, w.req.Header.Vers, w.req.Header.Proc, args)
		return w.accepted(stat, reply)
	}
	handler := c.Server.handlerFor(w.req.Header.Prog, w.req.Header.Proc)
	if handler == nil {
		Log.Errorf("No handler for %d.%d", w.req.Header.Prog, w.req.Header.Proc)
		if err := w.drain(ctx); err != nil {
			return err
		}
		return c.err(ctx, w, &ResponseCodeProcUnavailableError{})
	}
	if cred, ok := unixCred(w.req.Header.Cred); ok {
		ctx = context.WithValue(ctx, credKey{}, cred)
	}
	appError := c.call(ctx, handler, w)
	if appError != nil {
		Log.Debugf("%v: %v", w.req, appError)
	}
	if drainErr := w.drain(ctx); drainErr != nil {
		return drainErr
	}
	if appError != nil && !w.responded {
		if err := c.err(ctx, w, appError); err != nil {
			return err
		}
	}
	if !w.responded {
		Log.Errorf("Handler did not indicate response status via writing or erroring")
		if err := c.err(ctx, w, &ResponseCodeSystemError{}); err != nil {
			return err
		}
	}
	return nil
}

func (c *conn) err(ctx context.Context, w *response, err error) error {
	select {
	case <-ctx.Done():
		return nil
	default:
	}

	if w.err == nil {
		w.err = err
	}

	if w.responded {
		return nil
	}

	rpcErr := w.errorFmt(err)
	if writeErr := w.writeHeader(rpcErr.Code()); writeErr != nil {
		return writeErr
	}

	body, _ := rpcErr.MarshalBinary()
	return w.Write(body)
}

type request struct {
	xid uint32
	rpc.Header
	Body io.Reader
}

func (r *request) String() string {
	if r.Header.Prog == nfsServiceID {
		return fmt.Sprintf("RPC #%d (nfs.%s)", r.xid, NFSProcedure(r.Header.Proc))
	} else if r.Header.Prog == mountServiceID {
		return fmt.Sprintf("RPC #%d (mount.%s)", r.xid, MountProcedure(r.Header.Proc))
	}
	return fmt.Sprintf("RPC #%d (%d.%d)", r.xid, r.Header.Prog, r.Header.Proc)
}

type response struct {
	*conn
	writer    *bytes.Buffer
	responded bool
	err       error
	errorFmt  func(error) RPCError
	req       *request
	record    *[]byte // the request as read, until release
}

// records keeps requests' buffers for reuse: a WRITE's is up to
// maxRequest. Handlers copy what they keep of a request.
var records = sync.Pool{New: func() any { return new([]byte) }}

// release gives back the buffer the request was read into, once it is
// handled.
func (w *response) release() {
	if w.record != nil {
		records.Put(w.record)
		w.record = nil
	}
}

func (w *response) writeXdrHeader() error {
	err := xdr.Write(w.writer, &w.req.xid)
	if err != nil {
		return err
	}
	respType := uint32(1)
	err = xdr.Write(w.writer, &respType)
	if err != nil {
		return err
	}
	return nil
}

func (w *response) writeHeader(code ResponseCode) error {
	if w.responded {
		return ErrAlreadySent
	}
	w.responded = true
	if err := w.writeXdrHeader(); err != nil {
		return err
	}

	status := rpc.MsgAccepted
	if code == ResponseCodeAuthError || code == ResponseCodeRPCMismatch {
		status = rpc.MsgDenied
	}

	err := xdr.Write(w.writer, &status)
	if err != nil {
		return err
	}

	if status == rpc.MsgAccepted {
		// Write opaque_auth header.
		err = xdr.Write(w.writer, &rpc.AuthNull)
		if err != nil {
			return err
		}
	}

	return xdr.Write(w.writer, &code)
}

// Write a response to an xdr message
func (w *response) Write(dat []byte) error {
	if !w.responded {
		if err := w.writeHeader(ResponseCodeSuccess); err != nil {
			return err
		}
	}

	acc := 0
	for acc < len(dat) {
		n, err := w.writer.Write(dat[acc:])
		if err != nil {
			return err
		}
		acc += n
	}
	return nil
}

// accepted answers with an accepted reply: its accept_stat, and its body.
// TritonDrive: for Programs, whose accept_stat values are RFC 5531's.
func (w *response) accepted(stat uint32, body []byte) error {
	if w.responded {
		return ErrAlreadySent
	}
	w.responded = true
	if err := w.writeXdrHeader(); err != nil {
		return err
	}
	for _, v := range []any{uint32(rpc.MsgAccepted), &rpc.AuthNull, stat} {
		if err := xdr.Write(w.writer, v); err != nil {
			return err
		}
	}
	_, err := w.writer.Write(body)
	return err
}

// drain reads the rest of the request frame if not consumed by the handler.
func (w *response) drain(ctx context.Context) error {
	if reader, ok := w.req.Body.(*io.LimitedReader); ok {
		if reader.N == 0 {
			return nil
		}
		// todo: wrap body in a context reader.
		_, err := io.CopyN(io.Discard, w.req.Body, reader.N)
		if err == nil || err == io.EOF {
			return nil
		}
		return err
	}
	return io.ErrUnexpectedEOF
}

func (w *response) finish(ctx context.Context) error {
	select {
	case w.conn.writeSerializer <- w.writer.Bytes():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *conn) readRequestHeader(ctx context.Context, reader *bufio.Reader) (w *response, err error) {
	fragment, err := xdr.ReadUint32(reader)
	if err != nil {
		if xdrErr, ok := err.(*xdr2.UnmarshalError); ok {
			if xdrErr.Err == io.EOF {
				return nil, io.EOF
			}
		}
		return nil, err
	}
	if fragment&(1<<31) == 0 {
		Log.Warnf("Warning: haven't implemented fragment reconstruction.\n")
		return nil, ErrInputInvalid
	}
	reqLen := fragment - uint32(1<<31)
	if reqLen < 40 || reqLen > maxRequest {
		return nil, ErrInputInvalid
	}

	// TritonDrive: the whole record is read before the request is handled,
	// so the next can be read while it is (ADR-0055).
	record := records.Get().(*[]byte)
	if cap(*record) < int(reqLen) {
		*record = make([]byte, reqLen)
	}
	*record = (*record)[:reqLen]
	defer func() {
		if w == nil {
			records.Put(record)
		}
	}()
	if _, err := io.ReadFull(reader, *record); err != nil {
		return nil, err
	}
	r := io.LimitedReader{R: bytes.NewReader(*record), N: int64(reqLen)}

	xid, err := xdr.ReadUint32(&r)
	if err != nil {
		return nil, err
	}
	reqType, err := xdr.ReadUint32(&r)
	if err != nil {
		return nil, err
	}
	if reqType != 0 { // 0 = request, 1 = response
		return nil, ErrInputInvalid
	}

	req := request{
		xid,
		rpc.Header{},
		&r,
	}
	if err = xdr.Read(&r, &req.Header); err != nil {
		return nil, err
	}

	return &response{
		conn:     c,
		req:      &req,
		errorFmt: basicErrorFormatter,
		// TODO: use a pool for these.
		writer: bytes.NewBuffer([]byte{}),
		record: record,
	}, nil
}
