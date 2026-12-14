package store

import (
	"context"
	"time"
)

type BugThreadLink struct {
	BugID         string    `json:"bugId"`
	EnvironmentID string    `json:"environmentId"`
	ThreadID      string    `json:"threadId"`
	ProjectID     string    `json:"projectId"`
	Title         string    `json:"title"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

const threadLinkColumns = `bug_id, environment_id, thread_id, project_id, title, created_at, updated_at`

func (s *Store) UpsertBugThreadLink(ctx context.Context, link BugThreadLink) error {
	createdAt, updatedAt := createTimestamps(link.CreatedAt, link.UpdatedAt)
	_, err := s.db.ExecContext(ctx, `INSERT INTO bug_thread_links (`+threadLinkColumns+`)
        VALUES (?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT (bug_id, environment_id, thread_id) DO UPDATE SET
            project_id = COALESCE(NULLIF(excluded.project_id, ''), project_id),
            title = COALESCE(NULLIF(excluded.title, ''), title),
            updated_at = excluded.updated_at
        WHERE (excluded.project_id <> '' AND excluded.project_id <> project_id)
           OR (excluded.title <> '' AND excluded.title <> title)`,
		link.BugID, link.EnvironmentID, link.ThreadID, link.ProjectID, link.Title,
		createdAt.Format(time.RFC3339Nano), updatedAt.Format(time.RFC3339Nano))
	return err
}

func (s *Store) DeleteBugThreadLink(ctx context.Context, bugID, environmentID, threadID string) error {
	return s.execExisting(ctx, `DELETE FROM bug_thread_links WHERE bug_id = ? AND environment_id = ? AND thread_id = ?`,
		bugID, environmentID, threadID)
}

func (s *Store) ListBugThreadLinks(ctx context.Context, bugID string) ([]BugThreadLink, error) {
	return queryAll(ctx, s.db, scanBugThreadLink, `SELECT `+threadLinkColumns+` FROM bug_thread_links
        WHERE bug_id = ? ORDER BY environment_id, thread_id`, bugID)
}

func scanBugThreadLink(row scanner) (BugThreadLink, error) {
	var link BugThreadLink
	var createdAt, updatedAt string
	err := row.Scan(&link.BugID, &link.EnvironmentID, &link.ThreadID, &link.ProjectID, &link.Title, &createdAt, &updatedAt)
	if err != nil {
		return link, err
	}
	link.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return link, err
	}
	link.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt)
	return link, err
}
