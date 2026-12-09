// TritonDrive: extended attributes (RFC 8276), through the FS's Xattrer.

package nfsv4

import (
	"slices"
	"strings"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/internal/xdr"
)

// setxattr_option4.
const (
	setxattrEither  = 0
	setxattrCreate  = 1
	setxattrReplace = 2
)

// maxXattrName bounds an attribute's name, without Linux's "user.".
const maxXattrName = 255 - len("user.")

func checkXattrName(name string) Status {
	switch {
	case name == "", strings.IndexByte(name, 0) >= 0:
		return ErrInval
	case len(name) > maxXattrName:
		return ErrNameTooLong
	}
	return OK
}

func (cp *compound) xattrer() (Xattrer, Status) {
	if st := cp.needFH(); st != OK {
		return nil, st
	}
	x, ok := cp.s.FS.(Xattrer)
	if !ok {
		return nil, ErrNotSupp
	}
	return x, OK
}

// opGetXattr implements GETXATTR (RFC 8276 section 8.4.1).
func (cp *compound) opGetXattr(d *xdr.Decoder, e *xdr.Encoder) Status {
	name := d.String(d.Remaining())
	if st := decodeErr(d); st != OK {
		return st
	}
	x, st := cp.xattrer()
	if st != OK {
		return st
	}
	if st := checkXattrName(name); st != OK {
		return st
	}
	val, err := x.GetXattr(&cp.req, cp.curFH, name)
	if err != nil {
		return cp.fsErr("GetXattr", err)
	}
	if avail := cp.maxResp - (e.Len() - cp.replyStart) - 64; len(val)+4 > avail {
		return ErrRepTooBig
	}
	e.Opaque(val)
	return OK
}

// opSetXattr implements SETXATTR (RFC 8276 section 8.4.2).
func (cp *compound) opSetXattr(d *xdr.Decoder, e *xdr.Encoder) Status {
	option := d.Uint32()
	name := d.String(d.Remaining())
	val := d.Opaque(d.Remaining())
	if st := decodeErr(d); st != OK {
		return st
	}
	x, st := cp.xattrer()
	if st != OK {
		return st
	}
	if st := checkXattrName(name); st != OK {
		return st
	}
	if option > setxattrReplace {
		return ErrInval
	}
	if len(val) > MaxXattrSize {
		return ErrXattr2Big
	}
	ci := changeInfo{before: cp.changeOf(cp.curFH)}
	if err := x.SetXattr(&cp.req, cp.curFH, name, val, option == setxattrCreate, option == setxattrReplace); err != nil {
		return cp.fsErr("SetXattr", err)
	}
	ci.after = cp.changeOf(cp.curFH)
	cp.changed()
	encodeChangeInfo(e, ci)
	return OK
}

// opListXattrs implements LISTXATTRS (RFC 8276 section 8.4.3). Its cookie
// is the place in the sorted list of names.
func (cp *compound) opListXattrs(d *xdr.Decoder, e *xdr.Encoder) Status {
	cookie := d.Uint64()
	maxCount := d.Uint32()
	if st := decodeErr(d); st != OK {
		return st
	}
	x, st := cp.xattrer()
	if st != OK {
		return st
	}
	names, err := x.ListXattrs(&cp.req, cp.curFH)
	if err != nil {
		return cp.fsErr("ListXattrs", err)
	}
	slices.Sort(names)
	if cookie > uint64(len(names)) {
		return ErrBadCookie
	}
	limit := int(maxCount)
	if avail := cp.maxResp - (e.Len() - cp.replyStart) - 64; limit > avail {
		limit = avail
	}
	size := 8 + 4 + 4 // cookie, count, eof
	next := int(cookie)
	for next < len(names) {
		n := 4 + len(names[next]) + xdr.Pad(len(names[next]))
		if size+n > limit {
			break
		}
		size += n
		next++
	}
	if next == int(cookie) && next < len(names) {
		return ErrTooSmall
	}
	e.Uint64(uint64(next))
	e.Uint32(uint32(next - int(cookie)))
	for _, n := range names[cookie:next] {
		e.String(n)
	}
	e.Bool(next == len(names))
	return OK
}

// opRemoveXattr implements REMOVEXATTR (RFC 8276 section 8.4.4).
func (cp *compound) opRemoveXattr(d *xdr.Decoder, e *xdr.Encoder) Status {
	name := d.String(d.Remaining())
	if st := decodeErr(d); st != OK {
		return st
	}
	x, st := cp.xattrer()
	if st != OK {
		return st
	}
	if st := checkXattrName(name); st != OK {
		return st
	}
	ci := changeInfo{before: cp.changeOf(cp.curFH)}
	if err := x.RemoveXattr(&cp.req, cp.curFH, name); err != nil {
		return cp.fsErr("RemoveXattr", err)
	}
	ci.after = cp.changeOf(cp.curFH)
	cp.changed()
	encodeChangeInfo(e, ci)
	return OK
}
