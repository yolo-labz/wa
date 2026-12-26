package sqlitedrafts

import (
	"context"
	"database/sql"
	"fmt"
)

// outcomeColumns are the send-result columns added when draft.approve began
// to send. They are additive with defaults and every query names its columns,
// so a binary from before them still opens and writes the database. A row
// approved before them keeps outcome ” (no send was attempted).
var outcomeColumns = []struct{ name, ddl string }{
	{"outcome", "ALTER TABLE drafts ADD COLUMN outcome TEXT NOT NULL DEFAULT ''"},
	{"message_id", "ALTER TABLE drafts ADD COLUMN message_id TEXT NOT NULL DEFAULT ''"},
	{"accepted_at", "ALTER TABLE drafts ADD COLUMN accepted_at INTEGER NOT NULL DEFAULT 0"},
	{"outcome_detail", "ALTER TABLE drafts ADD COLUMN outcome_detail TEXT NOT NULL DEFAULT ''"},
}

// migrateIfNeeded adds the columns a database lacks. It asks the table, not
// PRAGMA user_version: schema.sql (this binary's and an older one's) resets
// that to 1 at every open, so after a rollback and a roll-forward the version
// would say the columns are missing when they are there.
func migrateIfNeeded(ctx context.Context, db *sql.DB) error {
	for _, c := range outcomeColumns {
		var n int
		if err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM pragma_table_info('drafts') WHERE name = ?", c.name).Scan(&n); err != nil {
			return fmt.Errorf("look up column %s: %w", c.name, err)
		}
		if n > 0 {
			continue
		}
		if _, err := db.ExecContext(ctx, c.ddl); err != nil {
			return fmt.Errorf("add column %s: %w", c.name, err)
		}
	}
	return nil
}
