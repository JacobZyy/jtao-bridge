package store

import (
	"context"
	"time"
)

// GetBugDetailCache returns sql.ErrNoRows on a miss.
func (s *Store) GetBugDetailCache(ctx context.Context, id string) ([]byte, string, error) {
	var data []byte
	var at string
	err := s.db.QueryRowContext(ctx, `SELECT detail_json, fetched_at FROM meegle_bug_detail_cache WHERE bug_id = ?`, id).Scan(&data, &at)
	return data, at, err
}

// BugDetailPatch uses nil for omitted fields and a pointer to "" for explicit clears.
type BugDetailPatch struct {
	Description, Reporter *string
	StoryID, StoryName    *string
}

// UpsertBugDetailCache commits the snapshot and its board projection together.
// Never write local workflow fields from the pre-fetch copy of the card.
func (s *Store) UpsertBugDetailCache(ctx context.Context, card BugCard, patch BugDetailPatch, data []byte, at time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO meegle_bug_detail_cache (bug_id, detail_json, fetched_at)
 VALUES (?, ?, ?) ON CONFLICT (bug_id) DO UPDATE SET
 detail_json = excluded.detail_json, fetched_at = excluded.fetched_at`, card.ID, string(data), at.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE bug_cards
 SET description = COALESCE(?1, description), reporter = COALESCE(?2, reporter),
     meegle_story_id = COALESCE(?3, meegle_story_id), meegle_story_name = COALESCE(?4, meegle_story_name),
     updated_at = ?5
 WHERE id = ?6 AND meegle_project_key = ?7 AND meegle_work_item_id = ?8
 AND (description <> ?1 OR reporter <> ?2 OR meegle_story_id <> ?3 OR meegle_story_name <> ?4)`,
		patch.Description, patch.Reporter, patch.StoryID, patch.StoryName, at.UTC(), card.ID, card.MeegleProjectKey, card.MeegleWorkItemID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}
