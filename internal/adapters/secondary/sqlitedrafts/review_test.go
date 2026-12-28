package sqlitedrafts_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/yolo-labz/wa/v2/internal/adapters/secondary/sqlitedrafts"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

func TestReviewByExpiryAndDecisionTime(t *testing.T) {
	ctx := t.Context()
	s, err := sqlitedrafts.Open(ctx, filepath.Join(t.TempDir(), "drafts.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	now := time.Now().Unix()
	put := func(id, profile string, created, decided int64) {
		t.Helper()
		d, err := domain.NewDraft(id, profile, domain.DraftKindSend, "{}", domain.MustJID("5511999999999@s.whatsapp.net"), created)
		if err != nil {
			t.Fatal(err)
		}
		if decided > 0 {
			d, err = d.Reject(decided, domain.DraftDeciderCLI, "private")
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Put(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	put("expired", "p", now-domain.DraftExpiryWindow, 0)
	put("first", "p", now-80, 0)
	put("next", "p", now-70, 0)
	put("latest", "p", now-120, now-1)
	put("older", "p", now-90, now-40)
	put("foreign", "other", now-100, now)
	put("foreign-open", "other", now-110, 0)
	rows, err := s.Review(ctx, "p", now, 0, 1)
	if err != nil || len(rows) != 3 || rows[0].ID != "first" || rows[1].ID != "next" || rows[2].ID != "latest" {
		t.Fatalf("open page with lookahead and last decision = %+v, %v", rows, err)
	}
	rows, err = s.Review(ctx, "p", now, 1, 1)
	if err != nil || len(rows) != 2 || rows[0].ID != "next" || rows[1].ID != "latest" {
		t.Fatalf("next page = %+v, %v", rows, err)
	}
}
