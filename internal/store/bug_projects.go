package store

import (
	"context"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

const projectFields = `name, meegle_project_key, feishu_chat_ids, workspace_root,
    repo_role, owned_paths, api_client_paths, delivery_mode,
    meegle_bug_type, meegle_resolve_field_key, meegle_role_hints, enabled, archived`
const projectPlaceholders = `?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?`

func (s *Store) CreateBugProject(ctx context.Context, project config.BugProjectConfig) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO bug_projects (`+projectFields+`, id)
        VALUES (`+projectPlaceholders+`, ?)`, projectArgs(project)...)
	return err
}

func (s *Store) GetBugProject(ctx context.Context, id string) (config.BugProjectConfig, error) {
	return scanBugProject(s.db.QueryRowContext(ctx, `SELECT id, `+projectFields+` FROM bug_projects WHERE id = ?`, id))
}

func (s *Store) ListBugProjects(ctx context.Context) ([]config.BugProjectConfig, error) {
	return queryAll(ctx, s.db, scanBugProject, `SELECT id, `+projectFields+` FROM bug_projects ORDER BY id`)
}

func (s *Store) UpdateBugProject(ctx context.Context, project config.BugProjectConfig) error {
	return s.execExisting(ctx, `UPDATE bug_projects SET (`+projectFields+`) = (`+projectPlaceholders+`) WHERE id = ?`,
		projectArgs(project)...)
}

func (s *Store) DeleteBugProject(ctx context.Context, id string) error {
	return s.execExisting(ctx, `DELETE FROM bug_projects WHERE id = ?`, id)
}

func projectArgs(project config.BugProjectConfig) []any {
	return []any{
		project.Name, project.MeegleProjectKey, jsonStrings(project.FeishuChatIDs), project.WorkspaceRoot,
		project.RepoRole, jsonStrings(project.OwnedPaths), jsonStrings(project.APIClientPaths), project.DeliveryMode,
		project.MeegleBugType, project.MeegleResolveFieldKey, jsonStrings(project.MeegleRoleHints), project.Enabled,
		project.Archived, project.ID,
	}
}

func scanBugProject(row scanner) (config.BugProjectConfig, error) {
	var project config.BugProjectConfig
	err := row.Scan(&project.ID, &project.Name, &project.MeegleProjectKey, (*jsonStrings)(&project.FeishuChatIDs), &project.WorkspaceRoot,
		&project.RepoRole, (*jsonStrings)(&project.OwnedPaths), (*jsonStrings)(&project.APIClientPaths), &project.DeliveryMode,
		&project.MeegleBugType, &project.MeegleResolveFieldKey, (*jsonStrings)(&project.MeegleRoleHints), &project.Enabled, &project.Archived)
	return project, err
}
