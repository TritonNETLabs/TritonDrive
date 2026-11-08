package vfs

import (
	"slices"
	"sort"
)

// patch is bytes written to parts of one block, kept apart from the rest of
// the block, which is not loaded for them (ADR-0054): a handle's writes
// before it syncs, or a file's logged writes before they are merged. Its
// extents are sorted, apart and not touching; offsets are within the block.
type patch struct {
	ext   []extent
	bytes int64
}

type extent struct {
	off  int64
	data []byte
}

func (e extent) end() int64 { return e.off + int64(len(e.data)) }

// put writes a copy of data at off, over what the patch held there.
func (p *patch) put(off int64, data []byte) {
	if len(data) == 0 {
		return
	}
	end := off + int64(len(data))
	// Written in order: the last extent grows.
	if n := len(p.ext); n > 0 && p.ext[n-1].end() == off {
		p.ext[n-1].data = append(p.ext[n-1].data, data...)
		p.bytes += int64(len(data))
		return
	}
	// The extents overlapping or touching [off, end) become one.
	i := sort.Search(len(p.ext), func(i int) bool { return p.ext[i].end() >= off })
	j := i
	lo, hi := off, end
	for j < len(p.ext) && p.ext[j].off <= end {
		lo, hi = min(lo, p.ext[j].off), max(hi, p.ext[j].end())
		j++
	}
	if i == j {
		p.ext = slices.Insert(p.ext, i, extent{off, slices.Clone(data)})
		p.bytes += int64(len(data))
		return
	}
	buf := make([]byte, hi-lo)
	for _, e := range p.ext[i:j] {
		copy(buf[e.off-lo:], e.data)
		p.bytes -= int64(len(e.data))
	}
	copy(buf[off-lo:], data)
	p.ext = slices.Replace(p.ext, i, j, extent{lo, buf})
	p.bytes += hi - lo
}

// putPatch writes every extent of q over p.
func (p *patch) putPatch(q *patch) {
	for _, e := range q.ext {
		p.put(e.off, e.data)
	}
}

// read copies what the patch holds of [off, off+len(dst)) over dst.
func (p *patch) read(dst []byte, off int64) {
	end := off + int64(len(dst))
	i := sort.Search(len(p.ext), func(i int) bool { return p.ext[i].end() > off })
	for ; i < len(p.ext) && p.ext[i].off < end; i++ {
		e := p.ext[i]
		lo, hi := max(off, e.off), min(end, e.end())
		copy(dst[lo-off:hi-off], e.data[lo-e.off:hi-e.off])
	}
}

// covers reports whether the patch holds every byte of [0, n).
func (p *patch) covers(n int64) bool {
	return n <= 0 || len(p.ext) == 1 && p.ext[0].off == 0 && p.ext[0].end() >= n
}

// clip drops what the patch holds at or past n.
func (p *patch) clip(n int64) {
	for i := len(p.ext) - 1; i >= 0; i-- {
		e := &p.ext[i]
		switch {
		case e.off >= n:
			p.bytes -= int64(len(e.data))
			p.ext = p.ext[:i]
		case e.end() > n:
			p.bytes -= e.end() - n
			e.data = e.data[:n-e.off]
		}
	}
}

// spans are the bytes the patch holds.
func (p *patch) spans() spans {
	s := make(spans, len(p.ext))
	for i, e := range p.ext {
		s[i] = span{e.off, e.end()}
	}
	return s
}
