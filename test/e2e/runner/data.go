package runner

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
)

// File is a test file: its name, size and SHA-256. Every file a scenario
// writes is known by its hash, so every read is checked byte for byte.
type File struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Sum  string `json:"sha256"`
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

// MakeSet writes random files of the sizes asked into dir.
func MakeSet(dir string, sizes map[string]int64) (Set, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Set{}, err
	}
	s := Set{Dir: dir}
	for name, size := range sizes {
		data := make([]byte, size)
		rand.Read(data)
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			return Set{}, err
		}
		sum := sha256.Sum256(data)
		s.Files = append(s.Files, File{Name: name, Size: size, Sum: hex.EncodeToString(sum[:])})
	}
	sort.Slice(s.Files, func(i, j int) bool { return s.Files[i].Name < s.Files[j].Name })
	return s, nil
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
