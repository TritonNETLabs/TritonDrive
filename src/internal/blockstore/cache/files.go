package cache

import (
	"os"
	"path/filepath"
	"runtime"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// blockPath is where a cached block lives: blocks/<first byte>/<id>.
func (c *Cache) blockPath(id blockstore.BlockID) string {
	hex := id.String()
	return filepath.Join(c.blocksDir, hex[:2], hex)
}

// writeBlock stores data as the file for id, atomically: written to a
// temporary file and renamed into place, so a reader never sees a partial
// block. With durable set, the data and the directory entry are fsync'd
// before it returns -- the guarantee a write-back acknowledgement rests on.
func (c *Cache) writeBlock(id blockstore.BlockID, data []byte, durable bool) error {
	tmp, err := os.CreateTemp(c.tmpDir, "blk-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once renamed

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if durable {
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	final := c.blockPath(id)
	dir := filepath.Dir(final)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Rename(tmpName, final); err != nil {
		return err
	}
	if durable {
		return syncDir(dir)
	}
	return nil
}

func (c *Cache) readBlock(id blockstore.BlockID) ([]byte, error) {
	return os.ReadFile(c.blockPath(id))
}

// readRange reads n bytes at off from id's file; a short file is an error.
func (c *Cache) readRange(id blockstore.BlockID, off, n int64) ([]byte, error) {
	f, err := os.Open(c.blockPath(id))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := make([]byte, n)
	if _, err := f.ReadAt(out, off); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Cache) removeBlock(id blockstore.BlockID) error {
	err := os.Remove(c.blockPath(id))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// syncDir makes a rename in dir durable. Windows cannot fsync a directory and
// does not need to; the daemon's supported platform is Linux.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
