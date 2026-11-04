package cloudsim

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// object is one stored object, as data faults see it: its key, size and
// time, and the file it is.
type object struct {
	Key  string
	Size int64
	Mod  time.Time
	file string
}

// store is an account's objects, as data faults act on them.
type store interface {
	objects() ([]object, error)
	remove(o object) error
	// changed tells the store an object's file changed under it.
	changed(o object) error
	// previous is the file holding an object's previous version, if kept.
	previous(o object) (string, bool)
	// usage is what the account stores: bytes and objects.
	usage() (int64, int)
}

// Selection picks the objects a data fault acts on: all of them, a count or
// a percentage, chosen at random (with Seed, the same each time), among
// those whose key starts with Prefix and that were written between Since
// and Until.
type Selection struct {
	All     bool      `json:"all,omitempty"`
	Count   int       `json:"count,omitempty"`
	Percent float64   `json:"percent,omitempty"`
	Prefix  string    `json:"prefix,omitempty"`
	Since   time.Time `json:"since,omitzero"`
	Until   time.Time `json:"until,omitzero"`
	Seed    uint64    `json:"seed,omitempty"`
}

func (s Selection) pick(all []object) ([]object, error) {
	var in []object
	for _, o := range all {
		if !strings.HasPrefix(o.Key, s.Prefix) || !s.Since.IsZero() && o.Mod.Before(s.Since) || !s.Until.IsZero() && o.Mod.After(s.Until) {
			continue
		}
		in = append(in, o)
	}
	var n int
	switch {
	case s.All:
		n = len(in)
	case s.Count > 0:
		n = min(s.Count, len(in))
	case s.Percent > 0 && s.Percent <= 100:
		n = int(float64(len(in))*s.Percent/100 + 0.5)
	case !s.Since.IsZero() || !s.Until.IsZero():
		n = len(in) // a time window alone means every object in it
	default:
		return nil, errors.New("select objects: all, a count, a percentage or a time window")
	}
	sort.Slice(in, func(i, j int) bool { return in[i].Key < in[j].Key })
	seed := s.Seed
	if seed == 0 {
		seed = rand.Uint64()
	}
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	rng.Shuffle(len(in), func(i, j int) { in[i], in[j] = in[j], in[i] })
	return in[:n], nil
}

// Data faults.
const (
	FaultDelete   = "delete"   // the objects are gone
	FaultCorrupt  = "corrupt"  // some of their bytes are flipped
	FaultTruncate = "truncate" // they lose their second half
	FaultStale    = "stale"    // they are their previous version again
	FaultWipe     = "wipe"     // the account is emptied
)

// Damage is what a data fault did.
type Damage struct {
	Account  string   `json:"account"`
	Fault    string   `json:"fault"`
	Affected int      `json:"affected"`
	Keys     []string `json:"keys,omitempty"` // the first hundred
}

// damage applies a data fault to the selected objects of an account.
func damage(st store, fault string, sel Selection) (Damage, error) {
	d := Damage{Fault: fault}
	if fault == FaultWipe {
		sel = Selection{All: true}
		fault = FaultDelete
	}
	all, err := st.objects()
	if err != nil {
		return Damage{}, err
	}
	picked, err := sel.pick(all)
	if err != nil {
		return Damage{}, err
	}
	for _, o := range picked {
		done, err := hurt(st, fault, o)
		if err != nil {
			return d, fmt.Errorf("%s %s: %w", fault, o.Key, err)
		}
		if done {
			d.Affected++
			if len(d.Keys) < 100 {
				d.Keys = append(d.Keys, o.Key)
			}
		}
	}
	// A store with more than its objects -- OneDrive's folders and recycle
	// bin -- is emptied of it too.
	if e, ok := st.(interface{ emptied() error }); ok && d.Fault == FaultWipe {
		return d, e.emptied()
	}
	return d, nil
}

// hurt applies a fault to one object. Damage is silent: the object keeps its
// time.
func hurt(st store, fault string, o object) (bool, error) {
	done, err := harm(st, fault, o)
	if done && err == nil && fault != FaultDelete {
		os.Chtimes(o.file, o.Mod, o.Mod)
	}
	return done, err
}

func harm(st store, fault string, o object) (bool, error) {
	switch fault {
	case FaultDelete:
		return true, st.remove(o)
	case FaultCorrupt:
		if o.Size == 0 {
			return false, nil
		}
		f, err := os.OpenFile(o.file, os.O_RDWR, 0)
		if err != nil {
			return false, err
		}
		defer f.Close()
		// Up to 16 bytes from the middle, each inverted.
		off, n := o.Size/2, min(o.Size-o.Size/2, 16)
		b := make([]byte, n)
		if _, err := f.ReadAt(b, off); err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		for i := range b {
			b[i] ^= 0xff
		}
		if _, err := f.WriteAt(b, off); err != nil {
			return false, err
		}
		return true, st.changed(o)
	case FaultTruncate:
		if err := os.Truncate(o.file, o.Size/2); err != nil {
			return false, err
		}
		return true, st.changed(o)
	case FaultStale:
		prev, ok := st.previous(o)
		if !ok {
			return false, nil
		}
		if err := copyFile(prev, o.file); err != nil {
			return false, err
		}
		return true, st.changed(o)
	}
	return false, fmt.Errorf("unknown data fault %q (delete, corrupt, truncate, stale, wipe)", fault)
}

func copyFile(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	dst, err := os.Create(to)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		return err
	}
	return dst.Close()
}

// dirStore is objects kept as files under a folder, each key its path: an
// S3 bucket on versitygw's file-system backend, or a disk account. With
// versions set, the S3 proxy keeps each object's previous version there.
type dirStore struct {
	root     string
	versions string
	// skip names folders that hold no objects, such as versitygw's
	// .sgwtmp.
	skip map[string]bool

	mu      sync.Mutex
	at      time.Time
	bytes   int64
	count   int
	pending int64
}

func (d *dirStore) objects() ([]object, error) {
	var out []object
	err := filepath.WalkDir(d.root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if e.IsDir() {
			if d.skip[e.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(d.root, p)
		out = append(out, object{Key: filepath.ToSlash(rel), Size: info.Size(), Mod: info.ModTime(), file: p})
		return nil
	})
	return out, err
}

func (d *dirStore) file(key string) string { return filepath.Join(d.root, filepath.FromSlash(key)) }

func (d *dirStore) remove(o object) error {
	if err := os.Remove(o.file); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if d.versions != "" {
		os.Remove(filepath.Join(d.versions, filepath.FromSlash(o.Key)))
	}
	d.invalidate()
	return nil
}

func (d *dirStore) changed(object) error {
	d.invalidate()
	return nil
}

func (d *dirStore) previous(o object) (string, bool) {
	if d.versions == "" {
		return "", false
	}
	p := filepath.Join(d.versions, filepath.FromSlash(o.Key))
	_, err := os.Stat(p)
	return p, err == nil
}

// keep saves an object's current content as its previous version, before
// it is written again.
func (d *dirStore) keep(key string) error {
	if d.versions == "" || key == "" || strings.Contains(path.Clean("/"+key), "/../") {
		return nil
	}
	cur := d.file(key)
	if _, err := os.Stat(cur); err != nil {
		return nil // nothing to keep
	}
	return copyFile(cur, filepath.Join(d.versions, filepath.FromSlash(key)))
}

func (d *dirStore) invalidate() {
	d.mu.Lock()
	d.at = time.Time{}
	d.mu.Unlock()
}

// usage walks the folder at most every two seconds; writes since add up.
func (d *dirStore) usage() (int64, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if time.Since(d.at) > 2*time.Second {
		objs, _ := d.objects()
		d.bytes, d.count, d.pending = 0, len(objs), 0
		for _, o := range objs {
			d.bytes += o.Size
		}
		d.at = time.Now()
	}
	return d.bytes + d.pending, d.count
}

// wrote counts a write of n bytes into the usage until the next walk.
func (d *dirStore) wrote(n int64) {
	d.mu.Lock()
	d.pending += n
	d.mu.Unlock()
}
