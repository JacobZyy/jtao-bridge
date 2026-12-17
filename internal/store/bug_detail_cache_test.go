package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestBugDetailCache(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "board.db"))
	defer s.Close()
	card := BugCard{ID: "bug", SourceType: SourceMeegle, Title: "Original"}
	requireNoError(t, s.CreateBugCard(ctx, card))
	miss := func() {
		if _, _, err := s.GetBugDetailCache(ctx, card.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("expected cache miss, got %v", err)
		}
	}
	miss()
	for i, data := range []string{`{"v":1}`, `{"v":2}`} {
		at := time.Unix(int64(i), 123).UTC()
		changed, err := s.UpsertBugDetailCache(ctx, card, BugDetailPatch{}, []byte(data), at)
		requireNoError(t, err)
		assertEqual(t, changed, false)
		got, stamp, err := s.GetBugDetailCache(ctx, card.ID)
		requireNoError(t, err)
		assertEqual(t, string(got), data)
		assertEqual(t, stamp, at.Format(time.RFC3339Nano))
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM bug_cards WHERE id = ?", card.ID)
	requireNoError(t, err)
	miss()
}
