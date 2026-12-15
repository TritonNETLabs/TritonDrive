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
// sizes: blockFrames frames a block, 0 for the default. Its first save is
// made, so the pool's first full copy of its records is in.
func distantPool(t *testing.T, accounts int, settings map[string]string, blockFrames int) (*Server, *vfs.Volume, []string) {
	t.Helper()
	c := &clock{t: time.Now().UTC()}
	cfg := testConfig(t, vfstest.Keys(t), t.TempDir(), c)
	cfg.Crypto = crypto.Options{BlockFrames: blockFrames} // the real frames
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

// TestBigFileGoesUpAtOnce: a 64 MiB file to accounts that take half a
// second a request. In 4 MiB blocks one after another, its blocks alone
// took eight seconds; at once (ADR-0069), in 16 MiB blocks (ADR-0071),
// about two.
func TestBigFileGoesUpAtOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("measures time")
	}
	s, v, names := distantPool(t, 3, map[string]string{"latency": "500ms"}, 0)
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

// TestBigFileToBusyAccounts: accounts that take three requests a second,
// about what Google Drive takes, and refuse the rest for rate. In 4 MiB
// blocks, a big file's pieces rush them at first; each account's uploads
// come down to what it takes, at once (ADR-0069) and a second (ADR-0070),
// and a refused upload's retry goes first, so the file saves and no
// account rests. With uploads at once alone, accounts rested and most
// such files failed. In 16 MiB blocks (ADR-0071) a quarter of the
// requests: refused or not, saved with no account resting.
func TestBigFileToBusyAccounts(t *testing.T) {
	if testing.Short() {
		t.Skip("takes seconds")
	}
	for _, frames := range []int{crypto.DefaultSmallBlockFrames, crypto.DefaultBlockFrames} {
		s, v, _ := distantPool(t, 3, map[string]string{"latency": "200ms", "rate_limit": "3/1s"}, frames)
		refused := toBusyAccounts(t, s, v, frames/4)
		if frames == crypto.DefaultBlockFrames {
			continue
		}
		if refused == 0 {
			t.Fatal("no upload was refused: the accounts never pushed back")
		}
		st, err := s.store.current().Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range st.Backends {
			if b.UploadsPerSecond <= 0 || b.UploadsPerSecond > 32 {
				t.Errorf("account %s is held to %v uploads a second", b.Name, b.UploadsPerSecond)
			}
		}
		wantMetrics(t, scrape(t, s), `tritondrive_account_uploads_per_second{account="a-account"}`)
	}
}

// toBusyAccounts saves 64 MiB, failing the test if it fails or an account
// rests meanwhile, and returns how many uploads were refused.
func toBusyAccounts(t *testing.T, s *Server, v *vfs.Volume, mib int) uint64 {
	t.Helper()
	data := make([]byte, 64<<20)
	rand.Read(data)
	rested := map[string]bool{}
	stop, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
			accounts, _ := s.Accounts(ctx)
			for _, a := range accounts {
				if a.Rest != nil {
					rested[a.Name] = true
				}
			}
		}
	}()
	refusedBefore, start := s.metrics.UploadRefusals(), time.Now()
	err := v.WriteFile(ctx, "big", data, 0o644)
	took := time.Since(start)
	close(stop)
	<-watched
	if err != nil {
		t.Fatalf("%d MiB blocks, after %v: %v (rested: %v)", mib, took, err, rested)
	}
	refused := s.metrics.UploadRefusals() - refusedBefore
	t.Logf("64 MiB in %d MiB blocks to accounts taking 3 requests a second: %v, %d uploads refused", mib, took.Round(time.Millisecond), refused)
	if len(rested) > 0 {
		t.Errorf("%d MiB blocks: accounts rested: %v", mib, rested)
	}
	return refused
}
