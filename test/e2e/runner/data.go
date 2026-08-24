package runner

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"sort"
)

// File is a test file: its name, size and SHA-256. Every file a scenario
// writes is known by its hash, so every read is checked byte for byte. Its
// content follows from a seed, so any part of it can be made again.
type File struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Sum  string `json:"sha256"`
	seed [32]byte
}

// Content is the file's content.
func (f File) Content() io.Reader {
	return io.LimitReader(mrand.NewChaCha8(f.seed), f.Size)
}

// Prefix is the file's first n bytes, or all of it if it is shorter.
func (f File) Prefix(n int64) []byte {
	b, _ := io.ReadAll(io.LimitReader(f.Content(), n))
	return b
}

// Fixed is a file whose content follows from its name alone, the same on
// every run.
func Fixed(name string, size int64) File {
	f := File{Name: name, Size: size, seed: sha256.Sum256([]byte("tritondrive-e2e/" + name))}
	h := sha256.New()
	io.Copy(h, f.Content())
	f.Sum = hex.EncodeToString(h.Sum(nil))
	return f
}

// Set is test files in a local folder.
type Set struct {
	Dir   string
	Files []File
}

// SmokeFiles are the smoke scenarios' files: a large one, a middling one,
// twenty small ones, an empty one, and one whose name has a space.
func SmokeFiles() map[string]int64 {
	m := map[string]int64{"large.bin": 4 << 20, "medium.bin": 1 << 20, "empty.txt": 0, "with space.txt": 3000}
	for i := range 20 {
		m[fmt.Sprintf("small-%02d.bin", i)] = 16 << 10
	}
	return m
}

// Numbered is count files of a size, named f-00001.bin and on.
func Numbered(count int, size int64) map[string]int64 {
	m := make(map[string]int64, count)
	for i := range count {
		m[fmt.Sprintf("f-%05d.bin", i+1)] = size
	}
	return m
}

// MakeSet writes random files of the sizes asked into dir.
func MakeSet(dir string, sizes map[string]int64) (Set, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Set{}, err
	}
	s := Set{Dir: dir}
	for name, size := range sizes {
		f := File{Name: name, Size: size}
		rand.Read(f.seed[:])
		sum, err := writeFile(filepath.Join(dir, name), f.Content())
		if err != nil {
			return Set{}, err
		}
		f.Sum = sum
		s.Files = append(s.Files, f)
	}
	sort.Slice(s.Files, func(i, j int) bool { return s.Files[i].Name < s.Files[j].Name })
	return s, nil
}

// writeFile writes r to a new file and returns its SHA-256.
func writeFile(path string, r io.Reader) (string, error) {
	out, err := os.Create(path)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	w := bufio.NewWriterSize(io.MultiWriter(out, h), 1<<20)
	_, err = io.Copy(w, r)
	if err == nil {
		err = w.Flush()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return hex.EncodeToString(h.Sum(nil)), err
}

// Names are the set's file names.
func (s Set) Names() []string {
	out := make([]string, len(s.Files))
	for i, f := range s.Files {
		out[i] = f.Name
	}
	return out
}

// Bytes is the set's size.
func (s Set) Bytes() int64 {
	var n int64
	for _, f := range s.Files {
		n += f.Size
	}
	return n
}

// Verify checks dir holds every file of the set, byte for byte.
func (s Set) Verify(dir string) error {
	for _, f := range s.Files {
		got, err := sumFile(filepath.Join(dir, f.Name))
		if err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
		if got != f.Sum {
			return fmt.Errorf("%s: read back differs (sha256 %s, wrote %s)", f.Name, got, f.Sum)
		}
	}
	return nil
}

// VerifyHeads checks dir holds the first n bytes of every file.
func VerifyHeads(files []File, dir string, n int64) error {
	for _, f := range files {
		got, err := os.ReadFile(filepath.Join(dir, f.Name))
		if err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
		if want := f.Prefix(n); !bytes.Equal(got, want) {
			return fmt.Errorf("%s: its first %d bytes read back differ (%d bytes read)", f.Name, len(want), len(got))
		}
	}
	return nil
}

// Check checks data is the file's content.
func (f File) Check(data []byte) error {
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != f.Sum {
		return fmt.Errorf("%s: %d bytes read back differ (sha256 %s, wrote %s)", f.Name, len(data), got, f.Sum)
	}
	return nil
}

func sumFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
