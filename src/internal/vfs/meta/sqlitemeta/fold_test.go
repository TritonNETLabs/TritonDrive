package sqlitemeta

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Samba asks for each new name an SMB client creates (ADR-0033): in a
// folder of many thousands of files the lookup must use the index, not read
// the folder.
func TestLookupFoldUsesItsIndex(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "m.db"), meta.Options{BlocksOf: func([]byte) ([]blockstore.BlockID, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+lookupFoldSQL, 1, "x")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if p := strings.Join(plan, "; "); !strings.Contains(p, "names_by_folded") {
		t.Fatalf("plan %q does not use names_by_folded", p)
	}
}
