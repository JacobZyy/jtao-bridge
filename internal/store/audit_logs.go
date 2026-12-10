package store

import (
	"context"
	"time"
)

type AuditLog struct {
	ID        int64     `json:"id"`
	Action    string    `json:"action"`
	Actor     string    `json:"actor"`
	BugID     string    `json:"bugId"`
	Details   string    `json:"details"`
	CreatedAt time.Time `json:"createdAt"`
}

const auditLogColumns = `id, action, actor, bug_id, details, created_at`

func (s *Store) CreateAuditLog(ctx context.Context, log AuditLog) (int64, error) {
	result, err := s.db.ExecContext(ctx, `INSERT INTO audit_logs (action, actor, bug_id, details, created_at)
        VALUES (?, ?, ?, ?, ?)`, log.Action, log.Actor, log.BugID, log.Details, timestampOrNow(log.CreatedAt))
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (s *Store) GetAuditLog(ctx context.Context, id int64) (AuditLog, error) {
	return scanAuditLog(s.db.QueryRowContext(ctx, `SELECT `+auditLogColumns+` FROM audit_logs WHERE id = ?`, id))
}

func (s *Store) LatestAuditLog(ctx context.Context, action string) (AuditLog, error) {
	return scanAuditLog(s.db.QueryRowContext(ctx, `SELECT `+auditLogColumns+` FROM audit_logs WHERE action = ? ORDER BY id DESC LIMIT 1`, action))
}

func (s *Store) ListAuditLogs(ctx context.Context) ([]AuditLog, error) {
	return queryAll(ctx, s.db, scanAuditLog, `SELECT `+auditLogColumns+` FROM audit_logs ORDER BY id`)
}

func (s *Store) UpdateAuditLog(ctx context.Context, log AuditLog) error {
	return s.execExisting(ctx, `UPDATE audit_logs SET action = ?, actor = ?, bug_id = ?, details = ? WHERE id = ?`,
		log.Action, log.Actor, log.BugID, log.Details, log.ID)
}

func (s *Store) DeleteAuditLog(ctx context.Context, id int64) error {
	return s.execExisting(ctx, `DELETE FROM audit_logs WHERE id = ?`, id)
}

func scanAuditLog(row scanner) (AuditLog, error) {
	var log AuditLog
	err := row.Scan(&log.ID, &log.Action, &log.Actor, &log.BugID, &log.Details, &log.CreatedAt)
	log.CreatedAt = log.CreatedAt.UTC()
	return log, err
}
