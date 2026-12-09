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

type StoredAccount struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	JID       string    `json:"jid"`
	Status    string    `json:"status"`
	UpdatedAt time.Time `json:"updated_at"`
}

type StoredMessage struct {
	AccountID   string
	WAMessageID string
	ChatKey     string // namespaced primary key in chats table
	RawChatJID  string // raw WhatsApp JID (e.g. 15551234567@s.whatsapp.net)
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
	AccountID   string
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
	Accounts      int64
	Chats         int64
	Messages      int64
	MediaFiles    int64
	MediaBytes    int64
	IndexedChunks int64
	OldestMessage sql.NullTime
	NewestMessage sql.NullTime
}

func NewVaultStore(dsn string) (*VaultStore, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(6)
	db.SetConnMaxLifetime(30 * time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	vs := &VaultStore{db: db}
	if err := vs.EnsureSchema(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ensure schema: %w", err)
	}
	return vs, nil
}

func (s *VaultStore) Close() error {
	return s.db.Close()
}

// EnsureSchema runs idempotent migrations so auto-updates seamlessly upgrade existing databases.
func (s *VaultStore) EnsureSchema(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS accounts (
			id TEXT PRIMARY KEY,
			label TEXT NOT NULL DEFAULT '',
			jid TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'starting',
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE chats ADD COLUMN IF NOT EXISTS account_id TEXT NOT NULL DEFAULT 'default'`,
		`ALTER TABLE chats ADD COLUMN IF NOT EXISTS raw_jid TEXT NOT NULL DEFAULT ''`,
		`UPDATE chats SET raw_jid = jid WHERE raw_jid = ''`,
		`ALTER TABLE messages ADD COLUMN IF NOT EXISTS account_id TEXT NOT NULL DEFAULT 'default'`,
		`ALTER TABLE media ADD COLUMN IF NOT EXISTS account_id TEXT NOT NULL DEFAULT 'default'`,
		`ALTER TABLE search_chunks ADD COLUMN IF NOT EXISTS account_id TEXT NOT NULL DEFAULT 'default'`,
		`CREATE INDEX IF NOT EXISTS idx_chats_account ON chats (account_id, last_message_at DESC NULLS LAST)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_account_ts ON messages (account_id, timestamp DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_chunks_account_time ON search_chunks (account_id, started_at DESC)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func cleanUTF8(s string) string {
	// PostgreSQL TEXT columns reject NUL (\x00) bytes
	return strings.ReplaceAll(s, "\x00", "")
}

// MakeChatKey namespaces chats per account so two linked WhatsApp accounts chatting
// with the same contact never collide, while preserving backward compatibility.
func MakeChatKey(accountID, rawJID string) string {
	if accountID == "" || accountID == "default" {
		return rawJID
	}
	return accountID + "|" + rawJID
}

func (s *VaultStore) UpsertAccount(ctx context.Context, id, label, jid, status string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO accounts (id, label, jid, status, updated_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (id) DO UPDATE SET
			label = CASE WHEN EXCLUDED.label <> '' THEN EXCLUDED.label ELSE accounts.label END,
			jid = CASE WHEN EXCLUDED.jid <> '' THEN EXCLUDED.jid ELSE accounts.jid END,
			status = EXCLUDED.status,
			updated_at = NOW()
	`, cleanUTF8(id), cleanUTF8(label), cleanUTF8(jid), cleanUTF8(status))
	return err
}

func (s *VaultStore) GetAccountByJID(ctx context.Context, jid string) (*StoredAccount, error) {
	var a StoredAccount
	err := s.db.QueryRowContext(ctx, `
		SELECT id, label, jid, status, updated_at FROM accounts WHERE jid = $1 LIMIT 1
	`, jid).Scan(&a.ID, &a.Label, &a.JID, &a.Status, &a.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (s *VaultStore) UpsertChat(ctx context.Context, accountID, chatKey, rawJID, name string, isGroup bool, lastTS time.Time) error {
	if accountID == "" {
		accountID = "default"
	}
	cleanName := strings.TrimSpace(cleanUTF8(name))
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chats (jid, account_id, raw_jid, name, is_group, last_message_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, NOW())
		ON CONFLICT (jid) DO UPDATE SET
			account_id = EXCLUDED.account_id,
			raw_jid = CASE WHEN EXCLUDED.raw_jid <> '' THEN EXCLUDED.raw_jid ELSE chats.raw_jid END,
			name = CASE WHEN EXCLUDED.name <> '' THEN EXCLUDED.name ELSE chats.name END,
			is_group = chats.is_group OR EXCLUDED.is_group,
			last_message_at = GREATEST(COALESCE(chats.last_message_at, EXCLUDED.last_message_at), EXCLUDED.last_message_at),
			updated_at = NOW()
	`, cleanUTF8(chatKey), cleanUTF8(accountID), cleanUTF8(rawJID), cleanName, isGroup, lastTS)
	return err
}

func (s *VaultStore) SaveMessage(ctx context.Context, msg StoredMessage) (int64, error) {
	accountID := msg.AccountID
	if accountID == "" {
		accountID = "default"
	}
	chatKey := msg.ChatKey
	if chatKey == "" {
		chatKey = MakeChatKey(accountID, msg.RawChatJID)
	}
	if err := s.UpsertChat(ctx, accountID, chatKey, msg.RawChatJID, msg.ChatName, msg.IsGroup, msg.Timestamp); err != nil {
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
		quoted = sql.NullString{String: cleanUTF8(msg.QuotedWAID), Valid: true}
	}

	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO messages (
			account_id, wa_message_id, chat_jid, sender_jid, sender_name, is_from_me,
			timestamp, message_type, body, caption, quoted_wa_id, source, raw_meta
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13::jsonb)
		ON CONFLICT (chat_jid, wa_message_id) DO UPDATE SET
			sender_name = CASE WHEN EXCLUDED.sender_name <> '' THEN EXCLUDED.sender_name ELSE messages.sender_name END,
			body = CASE WHEN EXCLUDED.body <> '' THEN EXCLUDED.body ELSE messages.body END,
			caption = CASE WHEN EXCLUDED.caption <> '' THEN EXCLUDED.caption ELSE messages.caption END
		RETURNING id
	`,
		cleanUTF8(accountID),
		cleanUTF8(msg.WAMessageID),
		cleanUTF8(chatKey),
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
	`, cleanUTF8(chatKey))

	return id, nil
}

// MarkDeletedRemotely flags revoked messages without erasing your local backup.
func (s *VaultStore) MarkDeletedRemotely(ctx context.Context, chatKey, waMessageID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE messages
		SET is_deleted_remotely = TRUE
		WHERE chat_jid = $1 AND wa_message_id = $2
	`, cleanUTF8(chatKey), cleanUTF8(waMessageID))
	return err
}

func (s *VaultStore) SaveMedia(ctx context.Context, m StoredMedia) (int64, error) {
	accountID := m.AccountID
	if accountID == "" {
		accountID = "default"
	}
	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO media (
			account_id, message_id, chat_jid, media_type, mime_type, file_name,
			rel_path, file_size, sha256, width, height, duration_sec
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, 0), NULLIF($11, 0), NULLIF($12, 0))
		ON CONFLICT (message_id) DO UPDATE SET
			rel_path = EXCLUDED.rel_path,
			file_size = EXCLUDED.file_size,
			sha256 = EXCLUDED.sha256
		RETURNING id
	`,
		cleanUTF8(accountID),
		m.MessageID,
		cleanUTF8(m.ChatJID),
		m.MediaType,
		m.MimeType,
		cleanUTF8(m.FileName),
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
		SELECT id, account_id, message_id, chat_jid, media_type, mime_type, file_name, rel_path,
		       file_size, sha256, width, height, duration_sec
		FROM media
		WHERE id = $1
	`, mediaID).Scan(
		&m.ID, &m.AccountID, &m.MessageID, &m.ChatJID, &m.MediaType, &m.MimeType, &m.FileName,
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
			(SELECT COUNT(*) FROM accounts WHERE status = 'connected'),
			(SELECT COUNT(*) FROM chats),
			(SELECT COUNT(*) FROM messages),
			(SELECT COUNT(*) FROM media),
			(SELECT COALESCE(SUM(file_size), 0) FROM media),
			(SELECT COUNT(*) FROM search_chunks),
			(SELECT MIN(timestamp) FROM messages),
			(SELECT MAX(timestamp) FROM messages)
	`).Scan(
		&st.Accounts, &st.Chats, &st.Messages, &st.MediaFiles, &st.MediaBytes,
		&st.IndexedChunks, &st.OldestMessage, &st.NewestMessage,
	)
	return &st, err
}
