package store

import (
	"context"
	"database/sql"
	"time"
)

type BugWorkItemLink struct {
	BugID         string `json:"-"`
	WorkspacePath string `json:"workspacePath"`
	WorkItemID    string `json:"workItemId"`
	Title         string `json:"title"`
	State         string `json:"state"`
	Branch        string `json:"branch"`
	CommitHash    string `json:"commitHash"`
}

const linkColumns = `bug_id, workspace_path, work_item_id, title, state, branch, commit_hash`
const insertLink = `INSERT INTO bug_workitem_links (` + linkColumns + `) VALUES (?, ?, ?, ?, ?, ?, ?)`

func (s *Store) CreateBugWorkItemLink(ctx context.Context, link BugWorkItemLink) error {
	_, err := s.db.ExecContext(ctx, insertLink, linkArgs(link)...)
	return err
}

// Relinking by ID alone must preserve metadata recorded by Solo and the reconciler.
func (s *Store) UpsertBugWorkItemLink(ctx context.Context, link BugWorkItemLink) error {
	_, err := s.db.ExecContext(ctx, insertLink+`
        ON CONFLICT (bug_id, workspace_path, work_item_id) DO UPDATE SET
            title = COALESCE(NULLIF(excluded.title, ''), title),
            state = COALESCE(NULLIF(excluded.state, ''), state),
            branch = COALESCE(NULLIF(excluded.branch, ''), branch),
            commit_hash = COALESCE(NULLIF(excluded.commit_hash, ''), commit_hash)`, linkArgs(link)...)
	return err
}

// StartBugFix records a link and its fixing column before the worker may launch.
func (s *Store) StartBugFix(ctx context.Context, link BugWorkItemLink) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE bug_cards SET column_status = ?, updated_at = ?
		WHERE id = ? AND boundary_verdict = ? AND column_status <> ? AND external_sync_status <> ?`,
		ColumnFixing, time.Now().UTC(), link.BugID, BoundaryFrontendLocal, ColumnResolved, SyncInProgress)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	if _, err := tx.ExecContext(ctx, insertLink, linkArgs(link)...); err != nil {
		return err
	}
	return tx.Commit()
}

func linkArgs(link BugWorkItemLink) []any {
	return []any{link.BugID, link.WorkspacePath, link.WorkItemID, link.Title, link.State, link.Branch, link.CommitHash}
}

func (s *Store) GetBugWorkItemLink(ctx context.Context, bugID, workspacePath, workItemID string) (BugWorkItemLink, error) {
	return scanBugWorkItemLink(s.db.QueryRowContext(ctx, `SELECT `+linkColumns+` FROM bug_workitem_links
        WHERE bug_id = ? AND workspace_path = ? AND work_item_id = ?`, bugID, workspacePath, workItemID))
}

func (s *Store) ListBugWorkItemLinks(ctx context.Context, bugID string) ([]BugWorkItemLink, error) {
	return queryAll(ctx, s.db, scanBugWorkItemLink, `SELECT `+linkColumns+` FROM bug_workitem_links
        WHERE bug_id = ? ORDER BY workspace_path, work_item_id`, bugID)
}

func (s *Store) UpdateBugWorkItemLink(ctx context.Context, link BugWorkItemLink) error {
	return s.execExisting(ctx, `UPDATE bug_workitem_links SET title = ?, state = ?, branch = ?, commit_hash = ?
        WHERE bug_id = ? AND workspace_path = ? AND work_item_id = ?`, link.Title, link.State, link.Branch, link.CommitHash,
		link.BugID, link.WorkspacePath, link.WorkItemID)
}

func (s *Store) DeleteBugWorkItemLink(ctx context.Context, bugID, workspacePath, workItemID string) error {
	return s.execExisting(ctx, `DELETE FROM bug_workitem_links WHERE bug_id = ? AND workspace_path = ? AND work_item_id = ?`,
		bugID, workspacePath, workItemID)
}

func scanBugWorkItemLink(row scanner) (BugWorkItemLink, error) {
	var link BugWorkItemLink
	err := row.Scan(&link.BugID, &link.WorkspacePath, &link.WorkItemID, &link.Title, &link.State, &link.Branch, &link.CommitHash)
	return link, err
}
