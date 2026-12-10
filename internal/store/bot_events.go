package store

import (
	"context"
	"time"
)

type BotEvent struct {
	Channel        string    `json:"channel"`
	IdempotencyKey string    `json:"idempotencyKey"`
	ChatID         string    `json:"chatId"`
	MessageID      string    `json:"messageId"`
	SenderOpenID   string    `json:"senderOpenId"`
	Status         string    `json:"status"`
	Payload        []byte    `json:"payload"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

const botEventColumns = `channel, idempotency_key, chat_id, message_id, sender_open_id,
    status, payload, created_at, updated_at`

// CreateBotEvent atomically claims the event. It returns false for a duplicate key.
func (s *Store) CreateBotEvent(ctx context.Context, event BotEvent) (bool, error) {
	createdAt, updatedAt := createTimestamps(event.CreatedAt, event.UpdatedAt)
	count, err := s.changedRows(ctx, `INSERT INTO bot_events (`+botEventColumns+`)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT (channel, idempotency_key) DO NOTHING`,
		event.Channel, event.IdempotencyKey, event.ChatID, event.MessageID, event.SenderOpenID,
		event.Status, event.Payload, createdAt, updatedAt)
	return count == 1, err
}

func (s *Store) GetBotEvent(ctx context.Context, channel, idempotencyKey string) (BotEvent, error) {
	return scanBotEvent(s.db.QueryRowContext(ctx, `SELECT `+botEventColumns+`
        FROM bot_events WHERE channel = ? AND idempotency_key = ?`, channel, idempotencyKey))
}

func (s *Store) ListBotEvents(ctx context.Context) ([]BotEvent, error) {
	return queryAll(ctx, s.db, scanBotEvent, `SELECT `+botEventColumns+`
        FROM bot_events ORDER BY created_at, channel, idempotency_key`)
}

func (s *Store) UpdateBotEvent(ctx context.Context, event BotEvent) error {
	return s.execExisting(ctx, `UPDATE bot_events
        SET chat_id = ?, message_id = ?, sender_open_id = ?, status = ?, payload = ?, updated_at = ?
        WHERE channel = ? AND idempotency_key = ?`,
		event.ChatID, event.MessageID, event.SenderOpenID, event.Status, event.Payload, time.Now().UTC(),
		event.Channel, event.IdempotencyKey)
}

func (s *Store) DeleteBotEvent(ctx context.Context, channel, idempotencyKey string) error {
	return s.execExisting(ctx, `DELETE FROM bot_events WHERE channel = ? AND idempotency_key = ?`, channel, idempotencyKey)
}

func scanBotEvent(row scanner) (BotEvent, error) {
	var event BotEvent
	err := row.Scan(&event.Channel, &event.IdempotencyKey, &event.ChatID, &event.MessageID, &event.SenderOpenID,
		&event.Status, &event.Payload, &event.CreatedAt, &event.UpdatedAt)
	event.CreatedAt = event.CreatedAt.UTC()
	event.UpdatedAt = event.UpdatedAt.UTC()
	return event, err
}
