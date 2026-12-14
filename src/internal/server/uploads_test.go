package server

import (
	"crypto/rand"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

// Uploads at once (ADR-0069).

// distantPool is a server whose pool is over accounts of the slow memory
// provider, each with settings, with a Parity volume v and real block
// sizes. Its first save is made, so the pool's first full copy of its
// records is in.
func distantPool(t *testing.T, accounts int, settings map[string]string) (*Server, *vfs.Volume, []string) {
	t.Helper()
	c := &clock{t: time.Now().UTC()}
	cfg := testConfig(t, vfstest.Keys(t), t.TempDir(), c)
	cfg.Crypto = crypto.Options{} // the real geometry: 4 MiB blocks
	cfg.CacheBytes = 512 << 20
	cfg.ExtraProviders = []Provider{slowMemory()}
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.Setup(ctx, "admin", "correct horse")
	var names []string
	for i := range accounts {
		name := string(rune('a'+i)) + "-account"
		if _, err := s.AddAccount(ctx, AccountRequest{Name: name, Provider: "memory", Settings: settings, Quota: 1 << 40}); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := s.CreatePool(ctx, "distant", names); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateVolume(ctx, "v", "parity", 0); err != nil {
		t.Fatal(err)
	}
	v, _ := s.Volume(ctx, "v")
	if err := v.WriteFile(ctx, "first", []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	return s, v, names
}

// TestBigFileGoesUpAtOnce: a 64 MiB file, 16 blocks, to accounts that take
// half a second a request. One block after another, its blocks alone took
// eight seconds; together, about two.
func TestBigFileGoesUpAtOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("measures time")
	}
	s, v, names := distantPool(t, 3, map[string]string{"latency": "500ms"})
	data := make([]byte, 64<<20)
	rand.Read(data)
	sent := func() (n int64) {
		for _, name := range names {
			n += s.Metrics().Accounts.Window(name, 60).Requests
		}
		return n
	}
	before, start := sent(), time.Now()
	if err := v.WriteFile(ctx, "big", data, 0o644); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	t.Logf("64 MiB to accounts 500 ms away: %v, %.1f MiB/s, %d requests", took.Round(time.Millisecond), 64/took.Seconds(), sent()-before)
	if took >= 6*time.Second {
		t.Errorf("64 MiB took %v: its 16 blocks went up one after another", took)
	}
	got, err := v.ReadFile(ctx, "big")
	if err != nil || len(got) != len(data) || string(got[:4096]) != string(data[:4096]) || string(got[len(got)-4096:]) != string(data[len(data)-4096:]) {
		t.Fatalf("read back: %d bytes, %v", len(got), err)
	}
}

// TestBigFileToBusyAccounts: accounts that take ten requests a second and
// refuse the rest for rate. A big file's blocks rush them at first; each
// account's uploads at once come down to what it takes, and a refused
// upload's retry goes first, so the file saves and no account rests.
func TestBigFileToBusyAccounts(t *testing.T) {
	if testing.Short() {
		t.Skip("takes seconds")
	}
	s, v, _ := distantPool(t, 3, map[string]string{"latency": "200ms", "rate_limit": "10/1s"})
	data := make([]byte, 64<<20)
	rand.Read(data)
	refusedBefore, start := s.metrics.UploadRefusals(), time.Now()
	if err := v.WriteFile(ctx, "big", data, 0o644); err != nil {
		t.Fatal(err)
	}
	refused := s.metrics.UploadRefusals() - refusedBefore
	t.Logf("64 MiB to accounts taking 10 requests a second: %v, %d uploads refused", time.Since(start).Round(time.Millisecond), refused)
	if refused == 0 {
		t.Fatal("no upload was refused: the accounts never pushed back")
	}
	accounts, err := s.Accounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range accounts {
		if a.Rest != nil {
			t.Errorf("account %s rests: %+v", a.Name, a.Rest)
		}
	}
}
