package vfs

import (
	"context"
	"errors"
	"io/fs"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// RealName returns the name in directory dir that is name but for the case
// of its ASCII letters, as it is stored -- the first by name if several
// are (ADR-0033). Samba asks for it, through the mount, for each name an
// SMB client opens or creates that is not there as typed; without it Samba
// reads the whole folder each time.
//
// It fails with fs.ErrNotExist if no name matches, and with
// errors.ErrUnsupported where it cannot answer as Samba would: for a name
// with letters beyond ASCII, whose case it does not fold, and in a
// snapshot's view. Samba then reads the folder itself.
func (v *Volume) RealName(ctx context.Context, dir, name string) (string, error) {
	if v.at != nil || !isASCII(name) {
		return "", errors.ErrUnsupported
	}
	if !validName(name) {
		return "", fs.ErrNotExist
	}
	c, err := clean(dir)
	if err != nil {
		return "", pathErr("lookup", dir, err)
	}
	n, err := v.lookup(ctx, c)
	if err != nil {
		return "", pathErr("lookup", c, err)
	}
	if n.Kind != meta.Dir {
		return "", pathErr("lookup", c, ErrNotDir)
	}
	// Whoever may not list the folder may not learn its names this way.
	if err := v.allow(ctx, n, acl.ListDirectory); err != nil {
		return "", pathErr("lookup", c, err)
	}
	k, err := v.fs.meta.LookupFold(ctx, n.ID, name)
	if err != nil {
		return "", pathErr("lookup", c, err)
	}
	if v.hides(n.ID, k.Name) {
		return "", pathErr("lookup", c, fs.ErrNotExist)
	}
	return k.Name, nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
