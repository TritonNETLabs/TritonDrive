package server

import "testing"

// New shares let SMB clients cache nothing unless asked: a share is edited
// over several protocols unless said otherwise (ADR-0036). A change that
// leaves the setting out keeps it.
func TestSharesStartWithSMBCachingOff(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.SMB = true })
	x.admin()
	x.pool(2)
	x.s.CreateVolume(ctx, "v", "mirror", 0)
	on, off := true, false
	sh, err := x.s.CreateShare(ctx, ShareRequest{Name: "plain", Volume: "v", Path: "/plain"})
	if err != nil || !sh.SMBNoCaching {
		t.Fatalf("a new share: caching off = %v, %v; want off", sh.SMBNoCaching, err)
	}
	sh, err = x.s.CreateShare(ctx, ShareRequest{Name: "smb-only", Volume: "v", Path: "/smb", SMBNoCaching: &off})
	if err != nil || sh.SMBNoCaching {
		t.Fatalf("a share asked to let clients cache: caching off = %v, %v", sh.SMBNoCaching, err)
	}
	if sh, err = x.s.UpdateShare(ctx, "smb-only", ShareRequest{Volume: "v", Path: "/smb"}); err != nil || sh.SMBNoCaching {
		t.Fatalf("a change without the setting: caching off = %v, %v; want it kept on", sh.SMBNoCaching, err)
	}
	if sh, err = x.s.UpdateShare(ctx, "smb-only", ShareRequest{Volume: "v", Path: "/smb", SMBNoCaching: &on}); err != nil || !sh.SMBNoCaching {
		t.Fatalf("turning caching off: %v, %v", sh.SMBNoCaching, err)
	}
	if sh, err = x.s.UpdateShare(ctx, "plain", ShareRequest{Volume: "v", Path: "/plain"}); err != nil || !sh.SMBNoCaching {
		t.Fatalf("a change without the setting: caching off = %v, %v; want it kept off", sh.SMBNoCaching, err)
	}
}
