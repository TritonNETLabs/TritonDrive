package blockstore

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestSumAndString(t *testing.T) {
	// SHA-256("abc"), FIPS 180-2 test vector.
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	id := Sum([]byte("abc"))
	if id.String() != want {
		t.Fatalf("Sum(abc) = %s, want %s", id, want)
	}
	parsed, err := ParseID(want)
	if err != nil {
		t.Fatal(err)
	}
	if parsed != id {
		t.Fatal("ParseID(String()) did not round-trip")
	}
}

func TestParseIDRejectsBadInput(t *testing.T) {
	for _, s := range []string{
		"",
		"abc",
		"zz7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
		"ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad00",
	} {
		if _, err := ParseID(s); err == nil {
			t.Errorf("ParseID(%q) succeeded", s)
		}
	}
}

func TestIsZero(t *testing.T) {
	if !(BlockID{}).IsZero() {
		t.Fatal("zero id not reported as zero")
	}
	if Sum([]byte{1}).IsZero() {
		t.Fatal("real id reported as zero")
	}
}

func TestVerify(t *testing.T) {
	data := []byte("block")
	if err := Verify(Sum(data), data); err != nil {
		t.Fatalf("Verify(valid): %v", err)
	}
	if err := Verify(Sum(data), []byte("other")); !errors.Is(err, ErrIDMismatch) {
		t.Fatalf("Verify(mismatch) = %v", err)
	}
	if err := Verify(Sum(nil), nil); !errors.Is(err, ErrEmptyBlock) {
		t.Fatalf("Verify(empty) = %v", err)
	}
	big := make([]byte, MaxBlockSize+1)
	if err := Verify(BlockID{}, big); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Verify(too large) = %v", err)
	}
}

func TestResolveRange(t *testing.T) {
	tests := []struct {
		size, off, n int64
		start, end   int64
		wantErr      bool
	}{
		{100, 0, -1, 0, 100, false},
		{100, 0, 100, 0, 100, false},
		{100, 10, 5, 10, 15, false},
		{100, 100, 0, 100, 100, false},
		{100, 100, -1, 100, 100, false},
		{100, 99, 1, 99, 100, false},
		{100, 0, 0, 0, 0, false},
		{100, -1, 1, 0, 0, true},
		{100, 101, 0, 0, 0, true},
		{100, 0, 101, 0, 0, true},
		{100, 99, 2, 0, 0, true},
		{100, 0, -2, 0, 0, true},
	}
	for _, tt := range tests {
		start, end, err := ResolveRange(tt.size, tt.off, tt.n)
		if tt.wantErr {
			if !errors.Is(err, ErrInvalidRange) {
				t.Errorf("ResolveRange(%d,%d,%d) err = %v, want ErrInvalidRange", tt.size, tt.off, tt.n, err)
			}
			continue
		}
		if err != nil || start != tt.start || end != tt.end {
			t.Errorf("ResolveRange(%d,%d,%d) = %d,%d,%v want %d,%d", tt.size, tt.off, tt.n, start, end, err, tt.start, tt.end)
		}
	}
}

func TestIsWhole(t *testing.T) {
	if !IsWhole(10, 0, 10) || IsWhole(10, 1, 10) || IsWhole(10, 0, 9) {
		t.Fatal("IsWhole wrong")
	}
}

func TestSliceCopies(t *testing.T) {
	block := []byte("0123456789")
	got, err := Slice(block, 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte("234")) {
		t.Fatalf("Slice = %q", got)
	}
	got[0] = 'x'
	if block[2] != '2' {
		t.Fatal("Slice aliased the block")
	}
	if _, err := Slice(block, 8, 5); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("Slice past end: %v", err)
	}
}

func TestProfileContext(t *testing.T) {
	ctx := context.Background()
	if _, ok := ProfileFrom(ctx); ok {
		t.Fatal("profile present on a bare context")
	}
	if _, ok := ProfileFrom(WithProfile(ctx, "")); ok {
		t.Fatal("empty profile name reported as set")
	}
	name, ok := ProfileFrom(WithProfile(ctx, "mirror"))
	if !ok || name != "mirror" {
		t.Fatalf("ProfileFrom = %q, %v", name, ok)
	}
}
