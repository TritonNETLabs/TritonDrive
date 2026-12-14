package sqlitesystem_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore/sqlitesystem"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore/systemtest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb/watchtest"
)

func TestConformance(t *testing.T) {
	systemtest.Run(t, func(t *testing.T) systemstore.Store {
		s, err := sqlitesystem.Open(context.Background(), filepath.Join(t.TempDir(), "system.db"))
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}

// TestConformanceWatched runs the suite with the tables a pool's journal
// keeps watched and cut all the while (ADR-0066): their changes must
// rebuild them.
func TestConformanceWatched(t *testing.T) {
	systemtest.Run(t, func(t *testing.T) systemstore.Store {
		path := filepath.Join(t.TempDir(), "system.db")
		start := watchtest.Check(t, path, sqlitesystem.MergedTables...)
		s, err := sqlitesystem.Open(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		start()
		return s
	})
}

func TestDriver(t *testing.T) {
	ctx := context.Background()
	if _, err := systemstore.Open(ctx, "nosuch", "x"); err == nil {
		t.Fatal("opened an unknown driver")
	}
	path := filepath.Join(t.TempDir(), "system.db")
	s, err := systemstore.Open(ctx, "", path)
	if err != nil {
		t.Fatal(err)
	}
	s.Update(ctx, func(tx systemstore.Tx) error { return tx.SetSetting("k", []byte("v")) })
	s.Close()
	s, err = systemstore.Open(ctx, "sqlite", path) // reopen: migrations already applied
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.View(ctx, func(tx systemstore.Tx) error {
		if v, ok, _ := tx.Setting("k"); !ok || string(v) != "v" {
			t.Errorf("after reopen: %q %v", v, ok)
		}
		return nil
	})
}
