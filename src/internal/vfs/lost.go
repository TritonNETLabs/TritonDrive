package vfs

import (
	"cmp"
	"context"
	"slices"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// BlockUser is a file that uses a block: its volume and path.
type BlockUser struct {
	Volume string `json:"volume"`
	Path   string `json:"path"`
}

// Referenced counts the blocks ids that a file or a snapshot's version of
// one still uses: of the blocks lost, those whose loss still matters.
func (f *FS) Referenced(ctx context.Context, ids []blockstore.BlockID) (int64, error) {
	var n int64
	for _, id := range ids {
		refs, err := f.meta.Refs(ctx, id)
		if err != nil {
			return 0, err
		}
		if refs > 0 {
			n++
		}
	}
	return n, nil
}

// FilesUsing lists the files of every volume, as they are now, that use any
// of the blocks ids -- those a lost block leaves unreadable (ADR-0040) --
// by volume and path, a file with several names once for each. It reads
// every file's record, so it is for the pool page when blocks are lost, not
// for every request. Older versions that only snapshots keep are not
// listed, nor what the upload area holds.
func (f *FS) FilesUsing(ctx context.Context, ids []blockstore.BlockID) ([]BlockUser, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	want := make(map[blockstore.BlockID]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	vols, err := f.meta.Volumes(ctx)
	if err != nil {
		return nil, err
	}
	var out []BlockUser
	for _, rec := range vols {
		files, err := f.meta.VolumeFiles(ctx, rec.ID)
		if err != nil {
			return nil, err
		}
		v := &Volume{fs: f, rec: rec}
		for _, n := range files {
			bs, err := blocksOf(n.Content)
			if err != nil {
				return nil, err
			}
			if !slices.ContainsFunc(bs, func(id blockstore.BlockID) bool { return want[id] }) {
				continue
			}
			paths, err := v.PathsOf(ctx, n.ID)
			if err != nil {
				continue // gone since
			}
			for _, p := range paths {
				if areaOf(p) != UploadArea { // an upload not yet in place is no one's file
					out = append(out, BlockUser{Volume: rec.Name, Path: p})
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b BlockUser) int { return cmp.Or(cmp.Compare(a.Volume, b.Volume), cmp.Compare(a.Path, b.Path)) })
	return out, nil
}
