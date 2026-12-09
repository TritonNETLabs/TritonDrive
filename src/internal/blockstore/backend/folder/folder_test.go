package folder

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/backendtest"
)

var ctx = context.Background()

func TestContract(t *testing.T) {
	backendtest.Run(t, func(t *testing.T) backend.Backend {
		b, err := New("disk", "local/disk", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return b
	})
}

func TestContractThroughRegistry(t *testing.T) {
	backendtest.Run(t, func(t *testing.T) backend.Backend {
		b, err := backend.Open(ctx, backend.Config{Name: "disk", Provider: Provider, Domain: "local/disk",
			Settings: map[string]string{"path": t.TempDir()}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	})
}

func TestSettings(t *testing.T) {
	for name, s := range map[string]map[string]string{
		"no path":     {},
		"unknown key": {"path": t.TempDir(), "colour": "x"},
	} {
		if _, err := backend.Open(ctx, backend.Config{Name: "d", Provider: Provider, Domain: "d", Settings: s}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	blocker := filepath.Join(t.TempDir(), "file")
	os.WriteFile(blocker, nil, 0o600)
	if _, err := New("d", "d", filepath.Join(blocker, "sub")); err == nil {
		t.Fatal("root under a file accepted")
	}
}

func TestObjectAndPrefixCoexist(t *testing.T) {
	b, _ := New("d", "d", t.TempDir())
	if err := b.Put(ctx, "a", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(ctx, "a/b", []byte("22")); err != nil {
		t.Fatal(err)
	}
	if got, _ := b.Get(ctx, "a", 0, -1); string(got) != "1" {
		t.Fatalf("a = %q", got)
	}
	if got, _ := b.Get(ctx, "a/b", 0, -1); string(got) != "22" {
		t.Fatalf("a/b = %q", got)
	}
}

func TestRejectsEscapingIDs(t *testing.T) {
	b, _ := New("d", "d", t.TempDir())
	for _, id := range []backend.ObjectID{"", "../x", "a/../../x", "a//b", "/abs", "a\\b", "a/./b", ".tmp-x", "x\x00y"} {
		if err := b.Put(ctx, id, []byte("x")); err == nil {
			t.Errorf("Put(%q) accepted", id)
		}
		if _, err := b.Get(ctx, id, 0, -1); err == nil || errors.Is(err, backend.ErrNotFound) {
			t.Errorf("Get(%q): %v", id, err)
		}
		if err := b.Delete(ctx, id); err == nil {
			t.Errorf("Delete(%q) accepted", id)
		}
		if _, err := b.Stat(ctx, id); err == nil {
			t.Errorf("Stat(%q) accepted", id)
		}
	}
}

func TestListSkipsTemporaryAndForeignFiles(t *testing.T) {
	root := t.TempDir()
	b, _ := New("d", "d", root)
	b.Put(ctx, "td/x", []byte("1"))
	os.WriteFile(filepath.Join(root, "td", ".tmp-123"), []byte("partial"), 0o600)
	os.WriteFile(filepath.Join(root, "notes.txt"), []byte("not ours"), 0o600)
	var ids []backend.ObjectID
	b.List(ctx, "", func(i backend.ObjectInfo) error { ids = append(ids, i.ID); return nil })
	if len(ids) != 1 || ids[0] != "td/x" {
		t.Fatalf("List = %v", ids)
	}
}

func TestUsageReportsTheDisk(t *testing.T) {
	b, _ := New("d", "d", t.TempDir())
	u, ok, err := backend.UsageOf(ctx, b)
	if errors.Is(err, backend.ErrNotSupported) || !ok {
		t.Skip("disk usage not available on this platform")
	}
	if err != nil || u.Total <= 0 || u.Used < 0 || u.Used > u.Total {
		t.Fatalf("usage = %+v, %v", u, err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := b.Usage(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Usage with a cancelled context: %v", err)
	}
	if b.Root() == "" {
		t.Fatal("Root empty")
	}
}

func TestListWalksOnlyThePrefix(t *testing.T) {
	root := t.TempDir()
	b, err := New("f", "local/f", root)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []backend.ObjectID{"td/p1/sb", "td/p1/b/x", "td/p2/sb", "tdx/other", "zz/elsewhere"} {
		if err := b.Put(context.Background(), id, []byte("1")); err != nil {
			t.Fatal(err)
		}
	}
	// An unreadable directory outside the prefix must not break a listing.
	os.MkdirAll(filepath.Join(root, "private"), 0o000)
	defer os.Chmod(filepath.Join(root, "private"), 0o755)
	list := func(prefix string) []string {
		t.Helper()
		var ids []string
		if err := b.List(context.Background(), prefix, func(o backend.ObjectInfo) error { ids = append(ids, string(o.ID)); return nil }); err != nil {
			t.Fatalf("List(%q): %v", prefix, err)
		}
		return ids
	}
	for prefix, want := range map[string]string{
		"td/":       "td/p1/b/x,td/p1/sb,td/p2/sb",
		"td/p1/":    "td/p1/b/x,td/p1/sb",
		"td/p1/s":   "td/p1/sb",
		"td":        "td/p1/b/x,td/p1/sb,td/p2/sb,tdx/other",
		"nothing/":  "",
		"td/../zz/": "", // never escapes or matches through ".."
	} {
		if got := strings.Join(list(prefix), ","); got != want {
			t.Errorf("List(%q) = %s, want %s", prefix, got, want)
		}
	}
}
