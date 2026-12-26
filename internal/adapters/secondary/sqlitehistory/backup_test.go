package sqlitehistory

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// TestAutoMigrateBackupRotation confirms every up-migration through
// OpenWithBackups writes a new snapshot and rotates older snapshots
// past BackupRetention oldest-first.
func TestAutoMigrateBackupRotation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "messages.db")
	backupsDir := filepath.Join(dir, "backups")

	// Seed a v3 database so OpenWithBackups has a real source to back up
	// before applying v4. We reach v3 via the migrateIfNeeded path with
	// no backups (opts=nil), then close the handle so the main Open can
	// take the lockedfile mutex.
	if err := seedV3DB(t, dbPath); err != nil {
		t.Fatalf("seedV3DB: %v", err)
	}

	// Pre-populate BackupRetention+5 stale snapshots with distinct
	// mtimes so rotation has something to prune.
	if err := os.MkdirAll(backupsDir, 0o700); err != nil {
		t.Fatalf("mkdir backups: %v", err)
	}
	base := time.Now().Add(-24 * time.Hour)
	for i := range BackupRetention + 5 {
		name := filepath.Join(backupsDir, fmt.Sprintf("messages.db.seed-%03d.bak", i))
		if err := os.WriteFile(name, []byte("seed"), 0o600); err != nil {
			t.Fatalf("seed backup: %v", err)
		}
		stamp := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(name, stamp, stamp); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
	}

	ctx := context.Background()
	store, err := OpenWithBackups(ctx, dbPath, backupsDir)
	if err != nil {
		t.Fatalf("OpenWithBackups: %v", err)
	}
	defer store.Close() //nolint:errcheck // test cleanup

	// After OpenWithBackups: one fresh snapshot written + rotation to
	// BackupRetention total. The fresh snapshot must survive.
	entries, err := os.ReadDir(backupsDir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	var bakCount int
	sawFresh := false
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "messages.db.") || !strings.HasSuffix(name, ".bak") {
			continue
		}
		bakCount++
		if !strings.HasPrefix(name, "messages.db.seed-") {
			sawFresh = true
		}
	}
	if bakCount != BackupRetention {
		t.Fatalf("rotation kept %d files, want %d", bakCount, BackupRetention)
	}
	if !sawFresh {
		t.Fatal("fresh pre-v4 backup was rotated away — rotator must preserve newest")
	}
}

// TestMigrationHistoryPopulated asserts the v4 `up` path records an
// entry in migration_history with the real backup_path, not the empty
// string the SQL file self-inserts during earlier attempts.
func TestMigrationHistoryPopulated(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "messages.db")
	backupsDir := filepath.Join(dir, "backups")
	if err := seedV3DB(t, dbPath); err != nil {
		t.Fatalf("seedV3DB: %v", err)
	}

	ctx := context.Background()
	store, err := OpenWithBackups(ctx, dbPath, backupsDir)
	if err != nil {
		t.Fatalf("OpenWithBackups: %v", err)
	}
	defer store.Close() //nolint:errcheck // test cleanup

	rows, err := store.db.QueryContext(ctx,
		`SELECT version, direction, backup_path FROM migration_history WHERE version = 4 AND direction = 'up' ORDER BY applied_at DESC`)
	if err != nil {
		t.Fatalf("select migration_history: %v", err)
	}
	defer rows.Close() //nolint:errcheck // read-only close

	var sawReal bool
	for rows.Next() {
		var version int
		var direction, backupPath string
		if err := rows.Scan(&version, &direction, &backupPath); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if backupPath == "" {
			continue
		}
		sawReal = true
		if !strings.Contains(backupPath, "messages.db.") || !strings.HasSuffix(backupPath, ".bak") {
			t.Fatalf("backup_path = %q; want messages.db.<ts>.bak shape", backupPath)
		}
		if _, err := os.Stat(backupPath); err != nil {
			// v4..v9 now produce six backups; retention keeps the newest five.
			files, readErr := os.ReadDir(backupsDir)
			if !os.IsNotExist(err) || readErr != nil || len(files) != 5 {
				t.Fatalf("unexpected v4 backup retention: stat=%v read=%v files=%d", err, readErr, len(files))
			}
		}
	}
	if !sawReal {
		t.Fatal("migration_history has no v4/up row with a non-empty backup_path")
	}
}

func TestOpenDoesNotRepeatMigrations(t *testing.T) {
	for _, tc := range []struct {
		name        string
		upgradeV8   bool
		wantBackups int
	}{
		{name: "fresh", wantBackups: BackupRetention},
		{name: "upgrade from v8", upgradeV8: true, wantBackups: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "messages.db")
			backupsDir := filepath.Join(dir, "backups")
			if tc.upgradeV8 {
				seedV8DB(t, dbPath)
			}

			rows, backups := openAndCountMigrations(t, dbPath, backupsDir)
			if rows != len(backedUpSteps) || len(backups) != tc.wantBackups {
				t.Errorf("first open: got %d history rows and %d backups, want %d and %d",
					rows, len(backups), len(backedUpSteps), tc.wantBackups)
			}
			if tc.upgradeV8 && len(backups) == 1 {
				db, err := sql.Open("sqlite", "file:"+backups[0]+"?mode=ro")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				if version := userVersion(t, db); version != 8 {
					t.Errorf("pre-upgrade backup user_version = %d, want 8", version)
				}
			}

			for restart := 1; restart <= 3; restart++ {
				gotRows, gotBackups := openAndCountMigrations(t, dbPath, backupsDir)
				if gotRows != rows {
					t.Errorf("restart %d: got %d history rows, want %d", restart, gotRows, rows)
				}
				if !slices.Equal(gotBackups, backups) {
					t.Errorf("restart %d: got %d backups, want the original %d files",
						restart, len(gotBackups), len(backups))
				}
			}
		})
	}
}

func openAndCountMigrations(t *testing.T, dbPath, backupsDir string) (int, []string) {
	t.Helper()
	ctx := t.Context()
	store, err := OpenWithBackups(ctx, dbPath, backupsDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	if version := userVersion(t, store.db); version != 9 {
		t.Errorf("user_version = %d, want 9", version)
	}
	var rows int
	if err := store.db.QueryRowContext(ctx, "SELECT count(*) FROM migration_history").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	backups, err := filepath.Glob(filepath.Join(backupsDir, "messages.db.*.bak"))
	if err != nil {
		t.Fatal(err)
	}
	return rows, backups
}

func seedV8DB(t *testing.T, dbPath string) {
	t.Helper()
	if err := seedV3DB(t, dbPath); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, step := range backedUpSteps {
		if step.version > 8 {
			break
		}
		if err := applyBackedUpStep(t.Context(), db, nil, step.version, step.up); err != nil {
			t.Fatal(err)
		}
	}
	if version := userVersion(t, db); version != 8 {
		t.Fatalf("seeded user_version = %d, want 8", version)
	}
}

// seedV3DB creates a fresh SQLite file, applies the embedded schema,
// and drives migrateIfNeeded to PRAGMA user_version = 3. Closes the
// handle before returning so the subsequent OpenWithBackups call can
// take the lockedfile mutex.
func seedV3DB(t *testing.T, dbPath string) error {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer db.Close() //nolint:errcheck // test cleanup

	ctx := context.Background()
	if _, err := db.ExecContext(ctx, schemaSQL); err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	// Run v2 + v3 migrations only. Then stamp user_version back to 3 so
	// OpenWithBackups sees pending v4.
	if err := migrateV2(ctx, db); err != nil {
		return fmt.Errorf("v2: %w", err)
	}
	if err := migrateV3(ctx, db); err != nil {
		return fmt.Errorf("v3: %w", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA user_version = 3"); err != nil {
		return fmt.Errorf("stamp v3: %w", err)
	}
	return nil
}
