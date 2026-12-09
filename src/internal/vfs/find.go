package vfs

import (
	"context"
	"path"
	"strings"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Found is an entry Find found.
type Found struct {
	Path  string
	Entry Entry
}

// FindLimit is how many entries Find looks at, at most, before it stops
// and says there may be more.
const FindLimit = 200_000

// Find looks below the folder dir, in folders ctx's actor may list, for
// entries whose names have every one of words in them, in any case. It
// returns at most max, the shallowest first, and whether there may be
// more. Folders it may not list are passed over.
func (v *Volume) Find(ctx context.Context, dir string, words []string, max int) ([]Found, bool, error) {
	c, err := clean(dir)
	if err != nil {
		return nil, false, pathErr("find", dir, err)
	}
	n, err := v.lookup(ctx, c)
	if err == nil && n.Kind != meta.Dir {
		err = ErrNotDir
	}
	if err == nil {
		err = v.allow(ctx, n, acl.ListDirectory)
	}
	if err != nil {
		return nil, false, pathErr("find", c, err)
	}
	want := make([]string, 0, len(words))
	for _, w := range words {
		if w = strings.ToLower(strings.TrimSpace(w)); w != "" {
			want = append(want, w)
		}
	}
	if len(want) == 0 || max <= 0 {
		return nil, false, nil
	}
	type folder struct {
		n meta.Inode
		p string
	}
	var out []Found
	queue := []folder{{n, c}}
	seen := 0
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		d := queue[0]
		queue = queue[1:]
		kids, err := v.children(ctx, d.n.ID)
		if err != nil {
			continue
		}
		for _, k := range kids {
			if seen++; seen > FindLimit {
				return out, true, nil
			}
			p := path.Join(d.p, k.Name)
			if matches(k.Name, want) {
				if len(out) == max {
					return out, true, nil
				}
				out = append(out, Found{Path: p, Entry: v.entry(ctx, k, k.Name)})
			}
			if k.Kind == meta.Dir && v.allow(ctx, k, acl.ListDirectory) == nil {
				queue = append(queue, folder{k, p})
			}
		}
	}
	return out, false, nil
}

// matches reports whether name has every one of words, which are in lower
// case, in it, in any case.
func matches(name string, words []string) bool {
	low := strings.ToLower(name)
	for _, w := range words {
		if !strings.Contains(low, w) {
			return false
		}
	}
	return true
}
