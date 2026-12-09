package sqlitesystem

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb"
)

// schemaThree makes a database as schema 3 left it: a user with an SMB
// password's Unix user id, one without, and NFS access to a share.
func schemaThree(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "system.db")
	db, err := sqlitedb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlitedb.Migrate(ctx, db, migrations[:3]); err != nil {
		t.Fatal(err)
	}
	err = db.Write(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`INSERT INTO users (name, hash, admin, created, smb, smb_uid) VALUES ('bob', x'00', 0, 1, x'01', 100004)`,
			`INSERT INTO users (name, hash, admin, created) VALUES ('amy', x'00', 1, 1)`,
			`INSERT INTO shares (name, volume, path, created) VALUES ('media', 'v', '/', 1)`,
			`INSERT INTO share_nfs (share_id, network, writable) VALUES (1, '10.0.0.0/8', 1)`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	return path
}

// TestUserIDsFromSchemaThree: an SMB user's Unix user id becomes their user
// id (ADR-0026); NFS clients act as nobody until told otherwise.
func TestUserIDsFromSchemaThree(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, schemaThree(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	err = s.View(ctx, func(tx systemstore.Tx) error {
		if u, err := tx.UserByUID(100004); err != nil || u.Name != "bob" || len(u.SMB) == 0 {
			t.Errorf("UserByUID = %+v, %v", u, err)
		}
		if u, _ := tx.UserByName("amy"); u.UID != 0 {
			t.Errorf("a user without an SMB password has id %d", u.UID)
		}
		if g, _ := tx.NFSGrants(); len(g) != 1 || g[0].User != "" || !g[0].Writable {
			t.Errorf("NFSGrants = %+v", g)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestMergeFromSchemaThree: a snapshot from before user ids for everyone
// brings no ids -- its namespace has no owners -- and its NFS access acts
// as nobody.
func TestMergeFromSchemaThree(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "into.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	users, shares, err := s.Merge(ctx, schemaThree(t))
	if err != nil || users != 2 || shares != 1 {
		t.Fatalf("Merge = %d, %d, %v", users, shares, err)
	}
	err = s.View(ctx, func(tx systemstore.Tx) error {
		if u, _ := tx.UserByName("bob"); u.UID != 0 || len(u.SMB) != 0 {
			t.Errorf("merged bob = %+v", u)
		}
		if g, _ := tx.NFSGrants(); len(g) != 1 || g[0].User != "" {
			t.Errorf("NFSGrants = %+v", g)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestDailyLimitsFromSchemaSeven: accounts registered before daily limits
// existed take their provider's (ADR-0037): Google Drive's, none for others.
func TestDailyLimitsFromSchemaSeven(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "system.db")
	db, err := sqlitedb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlitedb.Migrate(ctx, db, migrations[:7]); err != nil {
		t.Fatal(err)
	}
	err = db.Write(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`INSERT INTO accounts (name, provider, domain, settings, created) VALUES ('drive', 'gdrive', 'g/1', x'00', 1)`,
			`INSERT INTO accounts (name, provider, domain, settings, created) VALUES ('r2', 's3', 's/1', x'00', 1)`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	err = s.View(ctx, func(tx systemstore.Tx) error {
		if a, err := tx.Account("drive"); err != nil || a.DailyUpload != 750<<30 || a.DailyDownload != 10<<40 || a.AutoRebalance {
			t.Errorf("Drive account = %+v, %v", a, err)
		}
		if a, err := tx.Account("r2"); err != nil || a.DailyUpload != 0 || a.DailyDownload != 0 {
			t.Errorf("S3 account = %+v, %v", a, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
