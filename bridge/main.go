package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/lib/pq"
	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

type mediaJob struct {
	session *AccountSession
	msgID   int64
	chatKey string
	waMsgID string
	ts      time.Time
	desc    *MediaDescriptor
}

type AccountStatusDTO struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	JID       string `json:"jid"`
	Status    string `json:"status"`
	QRCode    string `json:"qr_code,omitempty"`
	HasQR     bool   `json:"has_qr"`
	UpdatedAt string `json:"updated_at"`
}

type AccountSession struct {
	mgr       *AccountManager
	accountID string
	label     string
	client    *whatsmeow.Client
	bot       *VaultBot
	nameCache sync.Map

	mu        sync.RWMutex
	status    string
	qrCode    string
	jid       string
	updatedAt time.Time
}

type AccountManager struct {
	container        *sqlstore.Container
	store            *VaultStore
	vaultAPIURL      string
	mediaDir         string
	qrDir            string
	tailscaleBaseURL string
	prefixes         []string
	dedicatedGroup   string
	maxMediaB        int64
	mediaQueue       chan mediaJob

	mu       sync.RWMutex
	sessions map[string]*AccountSession
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	dsn := envOr("DATABASE_URL", "postgres://vault:change_me_strong_password@localhost:5432/whatsapp_vault?sslmode=disable")
	vaultAPIURL := envOr("VAULT_API_URL", "http://localhost:8080")
	adminAddr := envOr("ADMIN_ADDR", ":8090")
	mediaDir := envOr("MEDIA_DIR", "./data/media")
	qrDir := envOr("QR_DIR", "/data/qr")
	tailscaleBaseURL := envOr("TAILSCALE_BASE_URL", "http://localhost:8080")
	prefixesRaw := envOr("BOT_PREFIXES", "?,!ask,!find,!media,!stats,!help")
	dedicatedGroup := envOr("BOT_DEDICATED_GROUP_NAME", "Vault AI")
	maxMediaMB, _ := strconv.ParseInt(envOr("MAX_MEDIA_MB", "100"), 10, 64)
	requestFullSync := strings.EqualFold(envOr("REQUEST_FULL_SYNC", "true"), "true")

	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		log.Fatalf("create media dir: %v", err)
	}

	vaultStore, err := NewVaultStore(dsn)
	if err != nil {
		log.Fatalf("connect vault db: %v", err)
	}
	defer vaultStore.Close()

	// Isolate whatsmeow internal session tables inside the `whatsmeow` Postgres schema
	sessionDSN := appendDSNParam(dsn, "search_path", "whatsmeow")

	// Request up to ~1 year of history sync on initial QR device pairing
	store.DeviceProps.Os = proto.String("WhatsApp Vault")
	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()
	store.DeviceProps.RequireFullSync = proto.Bool(requestFullSync)
	store.DeviceProps.HistorySyncConfig = &waCompanionReg.DeviceProps_HistorySyncConfig{
		FullSyncDaysLimit:             proto.Uint32(365),
		FullSyncSizeMbLimit:           proto.Uint32(1024),
		StorageQuotaMb:                proto.Uint32(1024),
		InlineInitialPayloadInE2EeMsg: proto.Bool(true),
	}

	ctx := context.Background()
	dbLog := waLog.Stdout("WhatsmeowDB", "WARN", true)
	container, err := sqlstore.New(ctx, "postgres", sessionDSN, dbLog)
	if err != nil {
		log.Fatalf("init whatsmeow sqlstore: %v", err)
	}

	var prefixes []string
	for _, p := range strings.Split(prefixesRaw, ",") {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			prefixes = append(prefixes, trimmed)
		}
	}

	mgr := &AccountManager{
		container:        container,
		store:            vaultStore,
		vaultAPIURL:      vaultAPIURL,
		mediaDir:         mediaDir,
		qrDir:            qrDir,
		tailscaleBaseURL: tailscaleBaseURL,
		prefixes:         prefixes,
		dedicatedGroup:   dedicatedGroup,
		maxMediaB:        maxMediaMB * 1024 * 1024,
		mediaQueue:       make(chan mediaJob, 4000),
		sessions:         make(map[string]*AccountSession),
	}
	mgr.startMediaWorkers(4)

	// Start internal multi-account management HTTP server for vault-api
	go mgr.serveAdminHTTP(adminAddr)

	// Load ALL previously paired WhatsApp accounts simultaneously
	devices, err := container.GetAllDevices(ctx)
	if err != nil {
		log.Fatalf("list whatsmeow devices: %v", err)
	}

	pairedCount := 0
	for i, dev := range devices {
		if dev.ID == nil {
			continue
		}
		jidStr := dev.ID.ToNonAD().String()
		accountID := dev.ID.User
		label := fmt.Sprintf("Account %d (%s)", i+1, dev.ID.User)
		if existing, err := vaultStore.GetAccountByJID(ctx, jidStr); err == nil && existing != nil {
			accountID = existing.ID
			if existing.Label != "" {
				label = existing.Label
			}
		} else if i == 0 {
			// Keep backward-compatible 'default' account ID for the first legacy account
			accountID = "default"
			label = "Primary (" + dev.ID.User + ")"
		}
		if _, err := mgr.attachDevice(accountID, label, dev); err != nil {
			log.Printf("[bridge] failed to start account %s: %v", accountID, err)
			continue
		}
		pairedCount++
	}

	// If no accounts are linked yet, automatically start the first QR pairing session
	if pairedCount == 0 {
		if _, err := mgr.StartNewPairing("Primary"); err != nil {
			log.Fatalf("start initial pairing: %v", err)
		}
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh
	log.Println("[bridge] shutting down gracefully...")
	mgr.DisconnectAll()
}

func (m *AccountManager) startMediaWorkers(workers int) {
	for i := 0; i < workers; i++ {
		go func() {
			for job := range m.mediaQueue {
				ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
				stored, err := DownloadAndSave(ctx, job.session.client, m.mediaDir, m.maxMediaB, job.chatKey, job.waMsgID, job.ts, job.desc)
				if err != nil {
					log.Printf("[media:%s] download skipped/failed for %s: %v", job.session.accountID, job.waMsgID, err)
					cancel()
					continue
				}
				if stored != nil {
					stored.AccountID = job.session.accountID
					stored.MessageID = job.msgID
					if _, serr := m.store.SaveMedia(ctx, *stored); serr != nil {
						log.Printf("[media:%s] db save failed for %s: %v", job.session.accountID, job.waMsgID, serr)
					}
				}
				cancel()
			}
		}()
	}
}

func (m *AccountManager) enqueueMedia(job mediaJob) {
	select {
	case m.mediaQueue <- job:
	default:
		log.Printf("[media] queue full, skipping async download for %s", job.waMsgID)
	}
}

func (m *AccountManager) attachDevice(accountID, label string, dev *store.Device) (*AccountSession, error) {
	clientLog := waLog.Stdout("WA-"+accountID, "INFO", true)
	client := whatsmeow.NewClient(dev, clientLog)
	bot := NewVaultBot(client, m.store, m.vaultAPIURL, m.mediaDir, m.tailscaleBaseURL, m.prefixes, m.dedicatedGroup)

	sess := &AccountSession{
		mgr:       m,
		accountID: accountID,
		label:     label,
		client:    client,
		bot:       bot,
		status:    "starting",
		updatedAt: time.Now().UTC(),
	}
	if dev.ID != nil {
		sess.jid = dev.ID.ToNonAD().String()
	}

	client.AddEventHandler(sess.handleEvent)

	m.mu.Lock()
	m.sessions[accountID] = sess
	m.mu.Unlock()

	_ = m.store.UpsertAccount(context.Background(), accountID, label, sess.jid, "starting")

	if dev.ID == nil {
		go sess.runQRPairing()
	} else {
		if err := client.Connect(); err != nil {
			return nil, fmt.Errorf("connect %s: %w", accountID, err)
		}
		sess.setState("connected", "", dev.ID.ToNonAD().String())
		log.Printf("[bridge:%s] connected as %s", accountID, dev.ID.String())
	}
	return sess, nil
}

// StartNewPairing creates a fresh whatsmeow device and opens a QR pairing channel for a new WhatsApp account.
func (m *AccountManager) StartNewPairing(label string) (*AccountSession, error) {
	m.mu.RLock()
	hasAny := len(m.sessions) > 0
	// Reuse an existing unpaired QR session if one is already waiting
	for _, s := range m.sessions {
		s.mu.RLock()
		st := s.status
		s.mu.RUnlock()
		if st == "qr" || st == "starting" {
			m.mu.RUnlock()
			if strings.TrimSpace(label) != "" {
				s.mu.Lock()
				s.label = strings.TrimSpace(label)
				s.mu.Unlock()
			}
			return s, nil
		}
	}
	m.mu.RUnlock()

	accountID := "default"
	if hasAny {
		accountID = fmt.Sprintf("acct-%d", time.Now().Unix())
	}
	cleanLabel := strings.TrimSpace(label)
	if cleanLabel == "" {
		if accountID == "default" {
			cleanLabel = "Primary"
		} else {
			cleanLabel = "WhatsApp " + accountID[len(accountID)-4:]
		}
	}

	dev := m.container.NewDevice()
	return m.attachDevice(accountID, cleanLabel, dev)
}

func (m *AccountManager) RemoveAccount(accountID string) error {
	m.mu.Lock()
	sess, ok := m.sessions[accountID]
	if ok {
		delete(m.sessions, accountID)
	}
	m.mu.Unlock()

	if !ok {
		return fmt.Errorf("account %q not active", accountID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = sess.client.Logout(ctx)
	sess.client.Disconnect()
	_ = sess.client.Store.Delete(ctx)
	_ = m.store.UpsertAccount(ctx, accountID, sess.label, sess.jid, "logged_out")
	m.writeLegacyQRFile()
	return nil
}

func (m *AccountManager) ListStatuses() []AccountStatusDTO {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AccountStatusDTO, 0, len(m.sessions))
	for _, s := range m.sessions {
		s.mu.RLock()
		out = append(out, AccountStatusDTO{
			ID:        s.accountID,
			Label:     s.label,
			JID:       s.jid,
			Status:    s.status,
			QRCode:    s.qrCode,
			HasQR:     s.status == "qr" && s.qrCode != "",
			UpdatedAt: s.updatedAt.Format(time.RFC3339),
		})
		s.mu.RUnlock()
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID == "default" {
			return true
		}
		if out[j].ID == "default" {
			return false
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (m *AccountManager) DisconnectAll() {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, s := range m.sessions {
		s.client.Disconnect()
	}
}

// writeLegacyQRFile keeps /data/qr/status.json updated for backward-compatible /api/qr polling.
func (m *AccountManager) writeLegacyQRFile() {
	if m.qrDir == "" {
		return
	}
	statuses := m.ListStatuses()
	state, code, jid := "starting", "", ""
	for _, st := range statuses {
		if st.HasQR {
			state, code, jid = "qr", st.QRCode, st.JID
			break
		}
	}
	if state != "qr" {
		for _, st := range statuses {
			if st.Status == "connected" {
				state, jid = "connected", st.JID
				break
			}
		}
	}
	writeQRStatus(m.qrDir, state, code, jid)
}

func (m *AccountManager) serveAdminHTTP(addr string) {
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/accounts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"accounts": m.ListStatuses()})
		case http.MethodPost:
			var body struct {
				Label string `json:"label"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			sess, err := m.StartNewPairing(body.Label)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
			// Give QR channel up to 3s to emit the first code
			for i := 0; i < 15; i++ {
				sess.mu.RLock()
				hasQR := sess.status == "qr" && sess.qrCode != ""
				sess.mu.RUnlock()
				if hasQR {
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
			sess.mu.RLock()
			dto := AccountStatusDTO{
				ID:        sess.accountID,
				Label:     sess.label,
				JID:       sess.jid,
				Status:    sess.status,
				QRCode:    sess.qrCode,
				HasQR:     sess.status == "qr" && sess.qrCode != "",
				UpdatedAt: sess.updatedAt.Format(time.RFC3339),
			}
			sess.mu.RUnlock()
			_ = json.NewEncoder(w).Encode(dto)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	mux.HandleFunc("/internal/accounts/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		id := strings.TrimPrefix(r.URL.Path, "/internal/accounts/")
		if r.Method == http.MethodDelete && id != "" {
			if err := m.RemoveAccount(id); err != nil {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"removed": id})
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	})

	log.Printf("[bridge] multi-account admin API listening on %s", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Printf("[bridge] admin HTTP error: %v", err)
	}
}

func (s *AccountSession) setState(status, qrCode, jid string) {
	s.mu.Lock()
	s.status = status
	s.qrCode = qrCode
	if jid != "" {
		s.jid = jid
	}
	s.updatedAt = time.Now().UTC()
	curJID := s.jid
	curLabel := s.label
	s.mu.Unlock()

	_ = s.mgr.store.UpsertAccount(context.Background(), s.accountID, curLabel, curJID, status)
	s.mgr.writeLegacyQRFile()
}

func (s *AccountSession) runQRPairing() {
	for {
		ctx := context.Background()
		qrChan, err := s.client.GetQRChannel(ctx)
		if err != nil {
			log.Printf("[qr:%s] GetQRChannel error: %v", s.accountID, err)
			return
		}
		if err := s.client.Connect(); err != nil {
			log.Printf("[qr:%s] connect error: %v", s.accountID, err)
			time.Sleep(5 * time.Second)
			continue
		}
		paired := false
		for evt := range qrChan {
			switch evt.Event {
			case "code":
				log.Printf("[qr:%s] === SCAN QR CODE FOR '%s' IN WHATSAPP -> LINKED DEVICES ===", s.accountID, s.label)
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
				s.setState("qr", evt.Code, "")
			case "success":
				jidStr := ""
				if s.client.Store.ID != nil {
					jidStr = s.client.Store.ID.ToNonAD().String()
				}
				s.setState("connected", "", jidStr)
				log.Printf("[qr:%s] paired '%s' successfully as %s", s.accountID, s.label, jidStr)
				paired = true
			case "timeout":
				log.Printf("[qr:%s] QR timed out; generating fresh QR...", s.accountID)
			default:
				log.Printf("[qr:%s] event: %s", s.accountID, evt.Event)
			}
		}
		if paired {
			return
		}
		// Keep regenerating fresh QR only if this session is still registered
		s.mgr.mu.RLock()
		_, stillActive := s.mgr.sessions[s.accountID]
		s.mgr.mu.RUnlock()
		if !stillActive {
			return
		}
		s.client.Disconnect()
		time.Sleep(2 * time.Second)
	}
}

func (s *AccountSession) handleEvent(rawEvt any) {
	switch evt := rawEvt.(type) {
	case *events.Message:
		go s.handleLiveMessage(evt)
	case *events.HistorySync:
		go s.handleHistorySync(evt)
	case *events.Connected:
		jidStr := ""
		if s.client.Store.ID != nil {
			jidStr = s.client.Store.ID.ToNonAD().String()
		}
		s.setState("connected", "", jidStr)
		log.Printf("[bridge:%s] WhatsApp session active (%s).", s.accountID, jidStr)
	case *events.LoggedOut:
		log.Printf("[bridge:%s] WhatsApp logged out (%v); clearing session for re-pair.", s.accountID, evt.Reason)
		_ = s.client.Store.Delete(context.Background())
		s.setState("logged_out", "", "")
		s.mgr.mu.Lock()
		delete(s.mgr.sessions, s.accountID)
		remaining := len(s.mgr.sessions)
		s.mgr.mu.Unlock()
		if remaining == 0 {
			_, _ = s.mgr.StartNewPairing(s.label)
		}
	}
}

func (s *AccountSession) handleLiveMessage(evt *events.Message) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	rawChatJID := evt.Info.Chat.ToNonAD()
	chatKey := MakeChatKey(s.accountID, rawChatJID.String())

	if protoMsg := evt.Message.GetProtocolMessage(); protoMsg != nil {
		if key := protoMsg.GetKey(); key != nil && key.GetID() != "" {
			_ = s.mgr.store.MarkDeletedRemotely(ctx, chatKey, key.GetID())
		}
		return
	}

	senderJID := evt.Info.Sender.ToNonAD()
	chatName := s.resolveChatName(ctx, rawChatJID, evt.Info.PushName, evt.Info.IsFromMe)
	senderName := s.resolveSenderName(ctx, senderJID, evt.Info.PushName, evt.Info.IsFromMe)

	msgType, body, caption, quotedID := extractMessageText(evt.Message)

	if s.bot.isOwnBotEcho(evt.Info.ID, body) {
		return
	}
	if s.bot.MaybeHandleCommand(ctx, rawChatJID, chatName, evt.Info.IsFromMe, evt.Info.ID, body) {
		return
	}

	mediaDesc := ExtractMedia(evt.Message)
	if body == "" && caption == "" && mediaDesc == nil {
		return
	}

	ts := evt.Info.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	msgID, err := s.mgr.store.SaveMessage(ctx, StoredMessage{
		AccountID:   s.accountID,
		WAMessageID: evt.Info.ID,
		ChatKey:     chatKey,
		RawChatJID:  rawChatJID.String(),
		ChatName:    chatName,
		IsGroup:     rawChatJID.Server == types.GroupServer,
		SenderJID:   senderJID.String(),
		SenderName:  senderName,
		IsFromMe:    evt.Info.IsFromMe,
		Timestamp:   ts,
		MessageType: msgType,
		Body:        body,
		Caption:     caption,
		QuotedWAID:  quotedID,
		Source:      "live",
	})
	if err != nil {
		log.Printf("[archive:%s] save live message failed: %v", s.accountID, err)
		return
	}

	if mediaDesc != nil {
		s.mgr.enqueueMedia(mediaJob{
			session: s,
			msgID:   msgID,
			chatKey: chatKey,
			waMsgID: evt.Info.ID,
			ts:      ts,
			desc:    mediaDesc,
		})
	}
}

func (s *AccountSession) handleHistorySync(evt *events.HistorySync) {
	if evt.Data == nil {
		return
	}
	convs := evt.Data.GetConversations()
	log.Printf("[history:%s] receiving sync batch (%s): %d conversations", s.accountID, evt.Data.GetSyncType().String(), len(convs))

	saved := 0
	failed := 0
	for _, conv := range convs {
		rawChatJID, err := types.ParseJID(conv.GetID())
		if err != nil {
			continue
		}
		rawChatJID = rawChatJID.ToNonAD()
		chatKey := MakeChatKey(s.accountID, rawChatJID.String())
		chatName := strings.TrimSpace(conv.GetName())
		if chatName == "" {
			chatName = s.resolveLocalContactName(rawChatJID)
		}

		for _, hist := range conv.GetMessages() {
			if hist.GetMessage() == nil {
				continue
			}
			parsed, err := s.client.ParseWebMessage(rawChatJID, hist.GetMessage())
			if err != nil || parsed == nil || parsed.Message == nil {
				continue
			}

			msgType, body, caption, quotedID := extractMessageText(parsed.Message)
			mediaDesc := ExtractMedia(parsed.Message)
			if body == "" && caption == "" && mediaDesc == nil {
				continue
			}

			senderJID := parsed.Info.Sender.ToNonAD()
			senderName := "Me"
			if !parsed.Info.IsFromMe {
				senderName = strings.TrimSpace(parsed.Info.PushName)
				if senderName == "" {
					senderName = s.resolveLocalContactName(senderJID)
				}
			}
			if chatName == "" && !parsed.Info.IsFromMe && strings.TrimSpace(parsed.Info.PushName) != "" && rawChatJID.Server != types.GroupServer {
				chatName = strings.TrimSpace(parsed.Info.PushName)
			}
			effectiveChatName := chatName
			if effectiveChatName == "" {
				effectiveChatName = rawChatJID.User
			}

			ts := parsed.Info.Timestamp.UTC()
			if ts.IsZero() {
				ts = time.Now().UTC()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			msgID, err := s.mgr.store.SaveMessage(ctx, StoredMessage{
				AccountID:   s.accountID,
				WAMessageID: parsed.Info.ID,
				ChatKey:     chatKey,
				RawChatJID:  rawChatJID.String(),
				ChatName:    effectiveChatName,
				IsGroup:     rawChatJID.Server == types.GroupServer,
				SenderJID:   senderJID.String(),
				SenderName:  senderName,
				IsFromMe:    parsed.Info.IsFromMe,
				Timestamp:   ts,
				MessageType: msgType,
				Body:        body,
				Caption:     caption,
				QuotedWAID:  quotedID,
				Source:      "history_sync",
			})
			cancel()
			if err != nil {
				failed++
				if failed <= 5 {
					log.Printf("[history:%s] save error (%s/%s): %v", s.accountID, chatKey, parsed.Info.ID, err)
				}
				continue
			}
			saved++
			if mediaDesc != nil {
				s.mgr.enqueueMedia(mediaJob{
					session: s,
					msgID:   msgID,
					chatKey: chatKey,
					waMsgID: parsed.Info.ID,
					ts:      ts,
					desc:    mediaDesc,
				})
			}
		}
	}
	log.Printf("[history:%s] archived %d messages from sync batch (errors=%d)", s.accountID, saved, failed)
}

func (s *AccountSession) resolveLocalContactName(jid types.JID) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if contact, err := s.client.Store.Contacts.GetContact(ctx, jid); err == nil {
		for _, candidate := range []string{contact.FullName, contact.FirstName, contact.BusinessName, contact.PushName} {
			if strings.TrimSpace(candidate) != "" {
				return strings.TrimSpace(candidate)
			}
		}
	}
	return jid.User
}

func (s *AccountSession) resolveChatName(ctx context.Context, chatJID types.JID, pushName string, isFromMe bool) string {
	key := chatJID.String()
	if cached, ok := s.nameCache.Load(key); ok {
		if str, ok := cached.(string); ok && str != "" {
			return str
		}
	}
	if chatJID.Server == types.GroupServer {
		if info, err := s.client.GetGroupInfo(ctx, chatJID); err == nil && info.Name != "" {
			s.nameCache.Store(key, info.Name)
			return info.Name
		}
	} else {
		if contact, err := s.client.Store.Contacts.GetContact(ctx, chatJID); err == nil {
			for _, candidate := range []string{contact.FullName, contact.FirstName, contact.BusinessName, contact.PushName} {
				if strings.TrimSpace(candidate) != "" {
					s.nameCache.Store(key, candidate)
					return candidate
				}
			}
		}
		if !isFromMe && strings.TrimSpace(pushName) != "" {
			s.nameCache.Store(key, pushName)
			return pushName
		}
	}
	return chatJID.User
}

func (s *AccountSession) resolveSenderName(ctx context.Context, senderJID types.JID, pushName string, isFromMe bool) string {
	if isFromMe {
		return "Me"
	}
	if strings.TrimSpace(pushName) != "" {
		return pushName
	}
	if contact, err := s.client.Store.Contacts.GetContact(ctx, senderJID); err == nil {
		for _, candidate := range []string{contact.FullName, contact.FirstName, contact.PushName} {
			if strings.TrimSpace(candidate) != "" {
				return candidate
			}
		}
	}
	return senderJID.User
}

func extractMessageText(m *waE2E.Message) (msgType, body, caption, quotedID string) {
	if m == nil {
		return "other", "", "", ""
	}
	if ep := m.GetEphemeralMessage(); ep != nil && ep.GetMessage() != nil {
		return extractMessageText(ep.GetMessage())
	}
	if vo := m.GetViewOnceMessage(); vo != nil && vo.GetMessage() != nil {
		return extractMessageText(vo.GetMessage())
	}
	if vo2 := m.GetViewOnceMessageV2(); vo2 != nil && vo2.GetMessage() != nil {
		return extractMessageText(vo2.GetMessage())
	}

	if txt := m.GetConversation(); txt != "" {
		return "text", txt, "", ""
	}
	if ext := m.GetExtendedTextMessage(); ext != nil {
		if ci := ext.GetContextInfo(); ci != nil {
			quotedID = ci.GetStanzaID()
		}
		return "text", ext.GetText(), "", quotedID
	}
	if img := m.GetImageMessage(); img != nil {
		if ci := img.GetContextInfo(); ci != nil {
			quotedID = ci.GetStanzaID()
		}
		return "image", "", img.GetCaption(), quotedID
	}
	if vid := m.GetVideoMessage(); vid != nil {
		if ci := vid.GetContextInfo(); ci != nil {
			quotedID = ci.GetStanzaID()
		}
		return "video", "", vid.GetCaption(), quotedID
	}
	if aud := m.GetAudioMessage(); aud != nil {
		return "audio", "", "", ""
	}
	if doc := m.GetDocumentMessage(); doc != nil {
		return "document", doc.GetFileName(), doc.GetCaption(), ""
	}
	if stk := m.GetStickerMessage(); stk != nil {
		return "sticker", "", "", ""
	}
	if loc := m.GetLocationMessage(); loc != nil {
		name := strings.TrimSpace(loc.GetName() + " " + loc.GetAddress())
		return "location", fmt.Sprintf("Location: %s (%.5f, %.5f)", name, loc.GetDegreesLatitude(), loc.GetDegreesLongitude()), "", ""
	}
	return "other", "", "", ""
}

func appendDSNParam(dsn, key, value string) string {
	if strings.Contains(dsn, key+"=") {
		return dsn
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + key + "=" + value
}

func writeQRStatus(dir, state, code, jid string) {
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	payload := map[string]string{
		"state":      state,
		"code":       code,
		"jid":        jid,
		"updated_at": time.Now().UTC().Format(time.RFC3339),
	}
	if b, err := json.Marshal(payload); err == nil {
		tmp := filepath.Join(dir, "status.json.tmp")
		dst := filepath.Join(dir, "status.json")
		if err := os.WriteFile(tmp, b, 0o644); err == nil {
			_ = os.Rename(tmp, dst)
		}
	}
}

func envOr(k, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return fallback
}
