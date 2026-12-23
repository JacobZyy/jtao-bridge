package store

import (
	"context"
	"time"
)

// v1 stored an arbitrary issue’s unfinished subset. Never read it as project metadata.
const resolveSchemaVersion = "v2:"

// GetResolveFieldsCache returns sql.ErrNoRows on a miss. An empty JSON array is a hit.
func (s *Store) GetResolveFieldsCache(ctx context.Context, projectKey, stateKey string) ([]byte, error) {
	var fields []byte
	err := s.db.QueryRowContext(ctx, `SELECT fields_json FROM meegle_resolve_field_cache
        WHERE meegle_project_key = ? AND target_state_key = ?`, projectKey, resolveSchemaVersion+stateKey).Scan(&fields)
	return fields, err
}

func (s *Store) UpsertResolveFieldsCache(ctx context.Context, projectKey, stateKey string, fieldsJSON []byte) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO meegle_resolve_field_cache
        (meegle_project_key, target_state_key, fields_json, updated_at) VALUES (?, ?, ?, ?)
        ON CONFLICT (meegle_project_key, target_state_key) DO UPDATE SET
            fields_json = excluded.fields_json, updated_at = excluded.updated_at`,
		projectKey, resolveSchemaVersion+stateKey, string(fieldsJSON), time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Store) DeleteResolveFieldsCache(ctx context.Context, projectKey, stateKey string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM meegle_resolve_field_cache
        WHERE meegle_project_key = ? AND target_state_key = ?`, projectKey, resolveSchemaVersion+stateKey)
	return err
}

func (s *Store) ListResolveFieldsCache(ctx context.Context, stateKey string) (map[string][]byte, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT meegle_project_key, fields_json
        FROM meegle_resolve_field_cache WHERE target_state_key = ?`, resolveSchemaVersion+stateKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byProject := make(map[string][]byte)
	for rows.Next() {
		var projectKey string
		var fields []byte
		if err := rows.Scan(&projectKey, &fields); err != nil {
			return nil, err
		}
		byProject[projectKey] = fields
	}
	return byProject, rows.Err()
}
