package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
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
	msgID   int64
	chatJID string
	waMsgID string
	ts      time.Time
	desc    *MediaDescriptor
}

type App struct {
	client     *whatsmeow.Client
	store      *VaultStore
	bot        *VaultBot
	mediaDir   string
	qrDir      string
	maxMediaB  int64
	nameCache  sync.Map // jid string -> friendly name
	mediaQueue chan mediaJob
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	dsn := envOr("DATABASE_URL", "postgres://vault:change_me_strong_password@localhost:5432/whatsapp_vault?sslmode=disable")
	vaultAPIURL := envOr("VAULT_API_URL", "http://localhost:8080")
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

	deviceStore, err := container.GetFirstDevice(ctx)
	if err != nil {
		log.Fatalf("get device store: %v", err)
	}

	clientLog := waLog.Stdout("Whatsmeow", "INFO", true)
	client := whatsmeow.NewClient(deviceStore, clientLog)

	var prefixes []string
	for _, p := range strings.Split(prefixesRaw, ",") {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			prefixes = append(prefixes, trimmed)
		}
	}

	bot := NewVaultBot(client, vaultStore, vaultAPIURL, mediaDir, tailscaleBaseURL, prefixes, dedicatedGroup)
	app := &App{
		client:     client,
		store:      vaultStore,
		bot:        bot,
		mediaDir:   mediaDir,
		qrDir:      qrDir,
		maxMediaB:  maxMediaMB * 1024 * 1024,
		mediaQueue: make(chan mediaJob, 2000),
	}
	app.startMediaWorkers(4)

	client.AddEventHandler(app.handleEvent)
	writeQRStatus(qrDir, "starting", "", "")

	if client.Store.ID == nil {
		qrChan, _ := client.GetQRChannel(ctx)
		if err := client.Connect(); err != nil {
			log.Fatalf("connect whatsmeow: %v", err)
		}
		for evt := range qrChan {
			switch evt.Event {
			case "code":
				log.Println("=== SCAN THIS QR CODE IN WHATSAPP -> SETTINGS -> LINKED DEVICES (or open http://localhost:8080) ===")
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
				writeQRStatus(qrDir, "qr", evt.Code, "")
			case "success":
				jidStr := ""
				if client.Store.ID != nil {
					jidStr = client.Store.ID.String()
				}
				writeQRStatus(qrDir, "connected", "", jidStr)
				log.Printf("[qr] paired successfully as %s", jidStr)
			case "timeout":
				log.Println("[qr] QR code timed out; restarting bridge to generate a fresh QR...")
				os.Exit(1)
			default:
				log.Printf("[qr] login event: %s", evt.Event)
			}
		}
	} else {
		if err := client.Connect(); err != nil {
			log.Fatalf("connect whatsmeow: %v", err)
		}
		writeQRStatus(qrDir, "connected", "", client.Store.ID.String())
		log.Printf("[bridge] connected as %s — archiving messages to %s", client.Store.ID.String(), mediaDir)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh
	log.Println("[bridge] shutting down gracefully...")
	client.Disconnect()
}

func (a *App) startMediaWorkers(workers int) {
	for i := 0; i < workers; i++ {
		go func() {
			for job := range a.mediaQueue {
				ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
				stored, err := DownloadAndSave(ctx, a.client, a.mediaDir, a.maxMediaB, job.chatJID, job.waMsgID, job.ts, job.desc)
				if err != nil {
					log.Printf("[media] download skipped/failed for %s: %v", job.waMsgID, err)
					cancel()
					continue
				}
				if stored != nil {
					stored.MessageID = job.msgID
					if _, serr := a.store.SaveMedia(ctx, *stored); serr != nil {
						log.Printf("[media] db save failed for %s: %v", job.waMsgID, serr)
					}
				}
				cancel()
			}
		}()
	}
}

func (a *App) enqueueMedia(job mediaJob) {
	select {
	case a.mediaQueue <- job:
	default:
		log.Printf("[media] queue full, skipping async download for %s", job.waMsgID)
	}
}

func (a *App) handleEvent(rawEvt any) {
	switch evt := rawEvt.(type) {
	case *events.Message:
		go a.handleLiveMessage(evt)
	case *events.HistorySync:
		go a.handleHistorySync(evt)
	case *events.Connected:
		jidStr := ""
		if a.client.Store.ID != nil {
			jidStr = a.client.Store.ID.String()
		}
		writeQRStatus(a.qrDir, "connected", "", jidStr)
		log.Println("[bridge] WhatsApp session active and listening.")
	case *events.LoggedOut:
		log.Printf("[bridge] WhatsApp logged out (%v); clearing session and restarting for fresh QR...", evt.Reason)
		_ = a.client.Store.Delete(context.Background())
		writeQRStatus(a.qrDir, "starting", "", "")
		os.Exit(1)
	}
}

func (a *App) handleLiveMessage(evt *events.Message) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// Record remote revocations without deleting your local vault copy
	if protoMsg := evt.Message.GetProtocolMessage(); protoMsg != nil {
		if key := protoMsg.GetKey(); key != nil && key.GetID() != "" {
			_ = a.store.MarkDeletedRemotely(ctx, evt.Info.Chat.ToNonAD().String(), key.GetID())
		}
		return
	}

	chatJID := evt.Info.Chat.ToNonAD()
	senderJID := evt.Info.Sender.ToNonAD()
	chatName := a.resolveChatName(ctx, chatJID, evt.Info.PushName, evt.Info.IsFromMe)
	senderName := a.resolveSenderName(ctx, senderJID, evt.Info.PushName, evt.Info.IsFromMe)

	msgType, body, caption, quotedID := extractMessageText(evt.Message)

	// Avoid archiving the bot's own Vault replies as user history
	if a.bot.isOwnBotEcho(evt.Info.ID, body) {
		return
	}

	// Check if this is an Option C query inside "Message Yourself" or the dedicated Vault group
	if a.bot.MaybeHandleCommand(ctx, chatJID, chatName, evt.Info.IsFromMe, evt.Info.ID, body) {
		return
	}

	mediaDesc := ExtractMedia(evt.Message)
	if body == "" && caption == "" && mediaDesc == nil {
		return // skip empty protocol/reaction-only stubs
	}

	ts := evt.Info.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	msgID, err := a.store.SaveMessage(ctx, StoredMessage{
		WAMessageID: evt.Info.ID,
		ChatJID:     chatJID.String(),
		ChatName:    chatName,
		IsGroup:     chatJID.Server == types.GroupServer,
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
		log.Printf("[archive] save live message failed: %v", err)
		return
	}

	if mediaDesc != nil {
		a.enqueueMedia(mediaJob{
			msgID:   msgID,
			chatJID: chatJID.String(),
			waMsgID: evt.Info.ID,
			ts:      ts,
			desc:    mediaDesc,
		})
	}
}

func (a *App) handleHistorySync(evt *events.HistorySync) {
	if evt.Data == nil {
		return
	}
	convs := evt.Data.GetConversations()
	log.Printf("[history] receiving sync batch (%s): %d conversations", evt.Data.GetSyncType().String(), len(convs))

	saved := 0
	failed := 0
	for _, conv := range convs {
		chatJID, err := types.ParseJID(conv.GetID())
		if err != nil {
			continue
		}
		chatJID = chatJID.ToNonAD()
		chatName := strings.TrimSpace(conv.GetName())
		if chatName == "" {
			chatName = a.resolveLocalContactName(chatJID)
		}

		for _, hist := range conv.GetMessages() {
			if hist.GetMessage() == nil {
				continue
			}
			parsed, err := a.client.ParseWebMessage(chatJID, hist.GetMessage())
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
					senderName = a.resolveLocalContactName(senderJID)
				}
			}
			if chatName == "" && !parsed.Info.IsFromMe && strings.TrimSpace(parsed.Info.PushName) != "" && chatJID.Server != types.GroupServer {
				chatName = strings.TrimSpace(parsed.Info.PushName)
			}
			effectiveChatName := chatName
			if effectiveChatName == "" {
				effectiveChatName = chatJID.User
			}

			ts := parsed.Info.Timestamp.UTC()
			if ts.IsZero() {
				ts = time.Now().UTC()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			msgID, err := a.store.SaveMessage(ctx, StoredMessage{
				WAMessageID: parsed.Info.ID,
				ChatJID:     chatJID.String(),
				ChatName:    effectiveChatName,
				IsGroup:     chatJID.Server == types.GroupServer,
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
					log.Printf("[history] save error (%s/%s): %v", chatJID.String(), parsed.Info.ID, err)
				}
				continue
			}
			saved++
			if mediaDesc != nil {
				a.enqueueMedia(mediaJob{
					msgID:   msgID,
					chatJID: chatJID.String(),
					waMsgID: parsed.Info.ID,
					ts:      ts,
					desc:    mediaDesc,
				})
			}
		}
	}
	log.Printf("[history] archived %d messages from sync batch (errors=%d)", saved, failed)
}

// resolveLocalContactName checks only the local whatsmeow contact store (never blocks on network).
func (a *App) resolveLocalContactName(jid types.JID) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if contact, err := a.client.Store.Contacts.GetContact(ctx, jid); err == nil {
		for _, candidate := range []string{contact.FullName, contact.FirstName, contact.BusinessName, contact.PushName} {
			if strings.TrimSpace(candidate) != "" {
				return strings.TrimSpace(candidate)
			}
		}
	}
	return jid.User
}

func (a *App) resolveChatName(ctx context.Context, chatJID types.JID, pushName string, isFromMe bool) string {
	key := chatJID.String()
	if cached, ok := a.nameCache.Load(key); ok {
		if s, ok := cached.(string); ok && s != "" {
			return s
		}
	}
	if chatJID.Server == types.GroupServer {
		if info, err := a.client.GetGroupInfo(ctx, chatJID); err == nil && info.Name != "" {
			a.nameCache.Store(key, info.Name)
			return info.Name
		}
	} else {
		if contact, err := a.client.Store.Contacts.GetContact(ctx, chatJID); err == nil {
			for _, candidate := range []string{contact.FullName, contact.FirstName, contact.BusinessName, contact.PushName} {
				if strings.TrimSpace(candidate) != "" {
					a.nameCache.Store(key, candidate)
					return candidate
				}
			}
		}
		if !isFromMe && strings.TrimSpace(pushName) != "" {
			a.nameCache.Store(key, pushName)
			return pushName
		}
	}
	return chatJID.User
}

func (a *App) resolveSenderName(ctx context.Context, senderJID types.JID, pushName string, isFromMe bool) string {
	if isFromMe {
		return "Me"
	}
	if strings.TrimSpace(pushName) != "" {
		return pushName
	}
	if contact, err := a.client.Store.Contacts.GetContact(ctx, senderJID); err == nil {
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
	// Unwrap ephemeral / view-once containers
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
