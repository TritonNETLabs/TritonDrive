package totp

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

// The RFCs' secret: "12345678901234567890" in ASCII.
var rfcSecret = []byte("12345678901234567890")

// TestRFC4226: the HOTP values for counters 0 to 9 (RFC 4226, appendix D).
func TestRFC4226(t *testing.T) {
	want := []string{"755224", "287082", "359152", "969429", "338314", "254676", "287922", "162583", "399871", "520489"}
	for i, w := range want {
		if got := Code(rfcSecret, int64(i)); got != w {
			t.Errorf("counter %d: %s, want %s", i, got, w)
		}
	}
}

// TestRFC6238: the SHA-1 values (RFC 6238, appendix B), whose last six
// digits are these codes.
func TestRFC6238(t *testing.T) {
	for _, tc := range []struct {
		unix int64
		code string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
		{20000000000, "353130"},
	} {
		at := time.Unix(tc.unix, 0)
		if got := Code(rfcSecret, Step(at)); got != tc.code {
			t.Errorf("at %d: %s, want %s", tc.unix, got, tc.code)
		}
		if step, ok := Check(rfcSecret, tc.code, at, 0); !ok || step != Step(at) {
			t.Errorf("at %d: Check = %d, %v", tc.unix, step, ok)
		}
	}
}

// TestCheck: a code is taken one step either side of now, as typed with a
// space or dash, and only after the last one taken.
func TestCheck(t *testing.T) {
	s := NewSecret()
	if len(s) != SecretSize {
		t.Fatalf("a secret of %d bytes", len(s))
	}
	now := time.Unix(1_800_000_000, 0)
	step := Step(now)
	for _, d := range []int64{-1, 0, 1} {
		if got, ok := Check(s, Code(s, step+d), now, 0); !ok || got != step+d {
			t.Errorf("the code %d steps away: %d, %v", d, got, ok)
		}
	}
	for _, d := range []int64{-2, 2} {
		if _, ok := Check(s, Code(s, step+d), now, 0); ok {
			t.Errorf("the code %d steps away is taken", d)
		}
	}
	c := Code(s, step)
	if _, ok := Check(s, c[:3]+" "+c[3:], now, 0); !ok {
		t.Error("a code with a space in it")
	}
	if _, ok := Check(s, c[:3]+"-"+c[3:], now, 0); !ok {
		t.Error("a code with a dash in it")
	}
	if _, ok := Check(s, c, now, step); ok {
		t.Error("a code taken again")
	}
	if _, ok := Check(s, Code(s, step-1), now, step-1); ok {
		t.Error("an earlier code after a later one")
	}
	if got, ok := Check(s, Code(s, step+1), now, step); !ok || got != step+1 {
		t.Error("the next code after one taken")
	}
	for _, bad := range []string{"", "12345", "1234567", "12a456", "１２３４５６"} {
		if _, ok := Check(s, bad, now, 0); ok {
			t.Errorf("%q is taken", bad)
		}
	}
}

// TestURI: the link an app reads.
func TestURI(t *testing.T) {
	u, err := url.Parse(URI("TritonDrive", "alice", rfcSecret))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme != "otpauth" || u.Host != "totp" || u.Path != "/TritonDrive:alice" {
		t.Errorf("the link: %s", u)
	}
	if q.Get("secret") != "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" || q.Get("issuer") != "TritonDrive" || q.Get("digits") != "6" || q.Get("period") != "30" {
		t.Errorf("its query: %v", q)
	}
	if strings.Contains(Encode(rfcSecret), "=") {
		t.Error("the secret is padded")
	}
}
