package sqlitemeta

import (
	"bytes"
	"errors"
	"maps"
	"testing"
)

// TestXattrEncoding: the column round-trips, in name order whatever the
// map's order, and damaged bytes fail to decode rather than read wrong.
func TestXattrEncoding(t *testing.T) {
	if b, err := encodeXattrs(nil); b != nil || err != nil {
		t.Fatalf("no attributes = %v, %v", b, err)
	}
	m := map[string][]byte{"user.b": []byte("two"), "user.a": {}, "user.c": {0, 1}}
	b, err := encodeXattrs(m)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte("\x01\x06user.a\x00\x06user.b\x03two\x06user.c\x02\x00\x01")
	if !bytes.Equal(b, want) {
		t.Fatalf("encoded %q, want %q", b, want)
	}
	got, err := decodeXattrs(b)
	if err != nil || !maps.EqualFunc(got, m, bytes.Equal) {
		t.Fatalf("decoded %q, %v", got, err)
	}
	for _, bad := range [][]byte{
		{},                      // no format byte
		{2, 1, 'a', 0},          // an unknown format
		{1, 6, 'u', 's'},        // a name cut short
		{1, 1, 'a'},             // no value length
		{1, 1, 'a', 5, 'x'},     // a value cut short
		{1, 0, 0},               // an empty name
		{1, 0x80},               // a length cut short
		append(want, 1, 'x', 9), // a trailing attribute cut short
	} {
		if _, err := decodeXattrs(bad); !errors.Is(err, errBadXattrs) {
			t.Errorf("decode %q = %v", bad, err)
		}
	}
}
