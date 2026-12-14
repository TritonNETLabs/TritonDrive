package redundancy

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
)

var (
	single  = Profile{Name: "single", Scheme: SchemeReplica, Copies: 1}
	mirror2 = Profile{Name: "mirror2", Scheme: SchemeReplica, Copies: 2}
)

const recordID = backend.ObjectID("td/" + testPool + "/j/0123456789abcdef/0000000000000000")

// holders lists the backends holding object id, and checks each copy.
func holders(t *testing.T, f *fixture, id backend.ObjectID, want []byte) []string {
	t.Helper()
	var out []string
	for _, m := range f.mems {
		if got, ok := m.Data(id); ok {
			if !bytes.Equal(got, want) {
				t.Errorf("%s holds a different copy", m.Name())
			}
			out = append(out, m.Name())
		}
	}
	return out
}

// TestRecordCopies (ADR-0066): a record goes whole to one more account
// than the strongest profile in use survives losing, each its own.
func TestRecordCopies(t *testing.T) {
	f := newFixture(t, mems(4), []Profile{single, mirror2, replica3, rs21}, withDefault("single"))
	data := []byte("a batch of record changes")
	for _, tc := range []struct {
		inUse []string
		want  int
	}{
		{nil, 1},
		{[]string{"single"}, 1},
		{[]string{"single", "mirror2"}, 2},
		{[]string{"standard"}, 2},
		{[]string{"single", "mirror", "nosuch"}, 3},
	} {
		f.store.SetRecordProfiles(true, tc.inUse)
		if n, _ := f.store.RecordCopies(); n != tc.want {
			t.Errorf("profiles %v: %d copies, want %d", tc.inUse, n, tc.want)
		}
		for _, m := range f.mems {
			m.Remove(recordID)
		}
		stored, err := f.store.PutRecord(ctx, recordID, data)
		if err != nil {
			t.Fatalf("profiles %v: %v", tc.inUse, err)
		}
		if got := holders(t, f, recordID, data); len(got) != tc.want || len(stored) != tc.want {
			t.Errorf("profiles %v: stored on %v (said %v), want %d accounts", tc.inUse, got, stored, tc.want)
		}
	}
}

// TestRecordsUseSpares: an account that fails a record's upload is
// replaced by another.
func TestRecordsUseSpares(t *testing.T) {
	f := newFixture(t, mems(4), []Profile{mirror2})
	f.store.SetRecordProfiles(true, []string{"mirror2"})
	for _, m := range f.mems[:2] {
		m.FailNext(memory.OpPut, 1, fmt.Errorf("%w: busy", backend.ErrUnavailable))
	}
	data := []byte("changes")
	if _, err := f.store.PutRecord(ctx, recordID, data); err != nil {
		t.Fatal(err)
	}
	if got := holders(t, f, recordID, data); len(got) != 2 {
		t.Fatalf("stored on %v, want 2 accounts", got)
	}
}

// TestRecordsNeedEnoughAccounts (ADR-0065, ADR-0066): while a journal
// keeps records, a write needs as many accounts taking uploads as its
// record goes to, even under a profile that needs fewer; with too few,
// records and writes fail, saying why, and nothing is uploaded.
func TestRecordsNeedEnoughAccounts(t *testing.T) {
	f := newFixture(t, mems(3), []Profile{single, mirror2}, withDefault("single"))
	f.store.SetRecordProfiles(true, []string{"single", "mirror2"})
	// Two accounts refuse their credentials: once asked, they take nothing.
	for _, m := range f.mems[1:] {
		m.FailNext(memory.OpPut, 1, fmt.Errorf("%w: InvalidAccessKeyId", backend.ErrCredentials))
	}
	if _, err := f.store.PutRecord(ctx, recordID, []byte("x")); err == nil {
		t.Fatal("a record went to one account of the two it needs")
	}
	var before []int
	for _, m := range f.mems {
		before = append(before, m.Calls(memory.OpPut))
	}
	if _, err := f.store.PutRecord(ctx, recordID, []byte("x")); !errors.Is(err, blockstore.ErrUnavailable) ||
		!strings.Contains(err.Error(), "refuses its credentials") {
		t.Fatalf("a record with one account taking uploads: %v; want it refused, saying why", err)
	}
	id, data := blockstoretest.NewBlock(1, 100)
	err := f.store.Put(ctx, id, data)
	if !errors.Is(err, blockstore.ErrUnavailable) || !strings.Contains(err.Error(), "records go to 2 accounts, 1 take") {
		t.Fatalf("a single-copy write whose record cannot follow: %v; want it refused, saying why", err)
	}
	for i, m := range f.mems {
		if n := m.Calls(memory.OpPut); n != before[i] {
			t.Errorf("%s asked for %d uploads bound to fail", m.Name(), n-before[i])
		}
	}
	st, err := f.store.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range st.Profiles {
		if p.WriteQuorum != 2 || p.Taking != 1 {
			t.Errorf("profile %s: needs %d, %d taking; want 2 and 1", p.Name, p.WriteQuorum, p.Taking)
		}
	}
	// No journal: the write needs only its own account.
	f.store.SetRecordProfiles(false, nil)
	if err := f.store.Put(ctx, id, data); err != nil {
		t.Fatalf("a single-copy write with no records kept: %v", err)
	}
}
