package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	_ "github.com/lib/pq"
)

type VaultStore struct {
	db *sql.DB
}

type StoredMessage struct {
	WAMessageID string
	ChatJID     string
	ChatName    string
	IsGroup     bool
	SenderJID   string
	SenderName  string
	IsFromMe    bool
	Timestamp   time.Time
	MessageType string
	Body        string
	Caption     string
	QuotedWAID  string
	Source      string
	RawMeta     map[string]any
}

type StoredMedia struct {
	ID          int64
	MessageID   int64
	ChatJID     string
	MediaType   string
	MimeType    string
	FileName    string
	RelPath     string
	FileSize    int64
	SHA256      string
	Width       int
	Height      int
	DurationSec int
}

type VaultStats struct {
	Chats          int64
	Messages       int64
	MediaFiles     int64
	MediaBytes     int64
	IndexedChunks  int64
	OldestMessage  sql.NullTime
	NewestMessage  sql.NullTime
}

func NewVaultStore(dsn string) (*VaultStore, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(30 * time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &VaultStore{db: db}, nil
}

func (s *VaultStore) Close() error {
	return s.db.Close()
}

func cleanUTF8(s string) string {
	// PostgreSQL TEXT columns reject NUL (\x00) bytes
	return strings.ReplaceAll(s, "\x00", "")
}

func (s *VaultStore) UpsertChat(ctx context.Context, jid, name string, isGroup bool, lastTS time.Time) error {
	cleanName := strings.TrimSpace(cleanUTF8(name))
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chats (jid, name, is_group, last_message_at, updated_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (jid) DO UPDATE SET
			name = CASE WHEN EXCLUDED.name <> '' THEN EXCLUDED.name ELSE chats.name END,
			is_group = chats.is_group OR EXCLUDED.is_group,
			last_message_at = GREATEST(COALESCE(chats.last_message_at, EXCLUDED.last_message_at), EXCLUDED.last_message_at),
			updated_at = NOW()
	`, jid, cleanName, isGroup, lastTS)
	return err
}

func (s *VaultStore) SaveMessage(ctx context.Context, msg StoredMessage) (int64, error) {
	if err := s.UpsertChat(ctx, msg.ChatJID, msg.ChatName, msg.IsGroup, msg.Timestamp); err != nil {
		return 0, fmt.Errorf("upsert chat: %w", err)
	}

	metaJSON := []byte("{}")
	if len(msg.RawMeta) > 0 {
		if b, err := json.Marshal(msg.RawMeta); err == nil {
			metaJSON = b
		}
	}

	var quoted sql.NullString
	if msg.QuotedWAID != "" {
		quoted = sql.NullString{String: msg.QuotedWAID, Valid: true}
	}

	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO messages (
			wa_message_id, chat_jid, sender_jid, sender_name, is_from_me,
			timestamp, message_type, body, caption, quoted_wa_id, source, raw_meta
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::jsonb)
		ON CONFLICT (chat_jid, wa_message_id) DO UPDATE SET
			sender_name = CASE WHEN EXCLUDED.sender_name <> '' THEN EXCLUDED.sender_name ELSE messages.sender_name END,
			body = CASE WHEN EXCLUDED.body <> '' THEN EXCLUDED.body ELSE messages.body END,
			caption = CASE WHEN EXCLUDED.caption <> '' THEN EXCLUDED.caption ELSE messages.caption END
		RETURNING id
	`,
		cleanUTF8(msg.WAMessageID),
		cleanUTF8(msg.ChatJID),
		cleanUTF8(msg.SenderJID),
		cleanUTF8(msg.SenderName),
		msg.IsFromMe,
		msg.Timestamp.UTC(),
		cleanUTF8(msg.MessageType),
		cleanUTF8(msg.Body),
		cleanUTF8(msg.Caption),
		quoted,
		msg.Source,
		string(metaJSON),
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("insert message: %w", err)
	}

	_, _ = s.db.ExecContext(ctx, `
		UPDATE chats
		SET message_count = (SELECT COUNT(*) FROM messages WHERE chat_jid = $1),
		    updated_at = NOW()
		WHERE jid = $1
	`, msg.ChatJID)

	return id, nil
}

// MarkDeletedRemotely flags revoked messages without erasing your local backup.
func (s *VaultStore) MarkDeletedRemotely(ctx context.Context, chatJID, waMessageID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE messages
		SET is_deleted_remotely = TRUE
		WHERE chat_jid = $1 AND wa_message_id = $2
	`, chatJID, waMessageID)
	return err
}

func (s *VaultStore) SaveMedia(ctx context.Context, m StoredMedia) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO media (
			message_id, chat_jid, media_type, mime_type, file_name,
			rel_path, file_size, sha256, width, height, duration_sec
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, 0), NULLIF($10, 0), NULLIF($11, 0))
		ON CONFLICT (message_id) DO UPDATE SET
			rel_path = EXCLUDED.rel_path,
			file_size = EXCLUDED.file_size,
			sha256 = EXCLUDED.sha256
		RETURNING id
	`,
		m.MessageID,
		m.ChatJID,
		m.MediaType,
		m.MimeType,
		m.FileName,
		m.RelPath,
		m.FileSize,
		m.SHA256,
		m.Width,
		m.Height,
		m.DurationSec,
	).Scan(&id)
	return id, err
}

func (s *VaultStore) GetMediaByID(ctx context.Context, mediaID int64) (*StoredMedia, error) {
	var m StoredMedia
	var w, h, d sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT id, message_id, chat_jid, media_type, mime_type, file_name, rel_path,
		       file_size, sha256, width, height, duration_sec
		FROM media
		WHERE id = $1
	`, mediaID).Scan(
		&m.ID, &m.MessageID, &m.ChatJID, &m.MediaType, &m.MimeType, &m.FileName,
		&m.RelPath, &m.FileSize, &m.SHA256, &w, &h, &d,
	)
	if err != nil {
		return nil, err
	}
	m.Width = int(w.Int64)
	m.Height = int(h.Int64)
	m.DurationSec = int(d.Int64)
	return &m, nil
}

func (s *VaultStore) GetStats(ctx context.Context) (*VaultStats, error) {
	var st VaultStats
	err := s.db.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*) FROM chats),
			(SELECT COUNT(*) FROM messages),
			(SELECT COUNT(*) FROM media),
			(SELECT COALESCE(SUM(file_size), 0) FROM media),
			(SELECT COUNT(*) FROM search_chunks),
			(SELECT MIN(timestamp) FROM messages),
			(SELECT MAX(timestamp) FROM messages)
	`).Scan(
		&st.Chats, &st.Messages, &st.MediaFiles, &st.MediaBytes,
		&st.IndexedChunks, &st.OldestMessage, &st.NewestMessage,
	)
	return &st, err
}
