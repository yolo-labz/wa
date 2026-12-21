package sqlitedrafts_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/yolo-labz/wa/v2/internal/adapters/secondary/sqlitedrafts"
	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/app/porttest"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

// The schema and the queries of the release before the outcome columns,
// verbatim: what a rolled-back binary runs.
const (
	oldSchema = `
CREATE TABLE IF NOT EXISTS drafts (
    id           TEXT PRIMARY KEY,
    profile      TEXT NOT NULL,
    kind         INTEGER NOT NULL,
    payload_json TEXT NOT NULL,
    target_jid   TEXT NOT NULL DEFAULT '',
    state        INTEGER NOT NULL,
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    decided_at   INTEGER NOT NULL DEFAULT 0,
    decided_by   TEXT NOT NULL DEFAULT '',
    reason       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_drafts_state_expiry ON drafts (profile, state, expires_at);
CREATE INDEX IF NOT EXISTS idx_drafts_target ON drafts (target_jid);
PRAGMA user_version = 1;`
	oldInsert = `
INSERT INTO drafts
    (id, profile, kind, payload_json, target_jid, state,
     created_at, expires_at, decided_at, decided_by, reason)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	oldApprove = `
UPDATE drafts
SET state = ?, decided_at = ?, decided_by = ?, reason = ?
WHERE profile = ? AND id = ?`
)

// An old database opens, its approved row has no outcome, and the old
// binary's statements still work on the migrated file (rollback), after which
// the new one opens it again (roll-forward).
func TestDraftsOldSchemaUpgradeRollbackRollForward(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "drafts.db")
	const target, created = "5511999999999@s.whatsapp.net", int64(1_700_000_000)
	asOldBinary := func(id string) {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		if _, err := db.ExecContext(ctx, oldSchema); err != nil {
			t.Fatalf("old schema: %v", err)
		}
		if _, err := db.ExecContext(ctx, oldInsert, id, "default", int(domain.DraftKindSend), `{"to":"`+target+`","body":"hi"}`,
			target, int(domain.DraftPendingReview), created, created+domain.DraftExpiryWindow, 0, "", ""); err != nil {
			t.Fatalf("old insert: %v", err)
		}
		if _, err := db.ExecContext(ctx, oldApprove, int(domain.DraftApproved), created+1, "cli", "", "default", id); err != nil {
			t.Fatalf("old approve: %v", err)
		}
	}
	for _, id := range []string{"before-upgrade", "during-rollback"} {
		asOldBinary(id)
		s, err := sqlitedrafts.Open(ctx, path)
		if err != nil {
			t.Fatalf("Open after %s: %v", id, err)
		}
		got, err := s.Get(ctx, "default", id)
		if err != nil || got.State != domain.DraftApproved || got.Result != (domain.DraftResult{}) {
			t.Errorf("%s: %s %+v %v, want approved with no outcome", id, got.State, got.Result, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDraftsMigrateIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "drafts.db")
	for i := range 3 {
		s, err := sqlitedrafts.Open(context.Background(), path)
		if err != nil {
			t.Fatalf("Open #%d: %v", i, err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close #%d: %v", i, err)
		}
	}
}

func TestDraftStoreContract(t *testing.T) {
	factory := func(t *testing.T) app.DraftStore {
		t.Helper()
		dir := t.TempDir()
		s, err := sqlitedrafts.Open(context.Background(), filepath.Join(dir, "drafts.db"))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	porttest.RunDraftStoreContract(t, factory)
}
