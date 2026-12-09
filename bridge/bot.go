package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const botReplyTag = "🔎 *Vault*"

type VaultBot struct {
	client             *whatsmeow.Client
	store              *VaultStore
	vaultAPIURL        string
	mediaDir           string
	tailscaleBaseURL   string
	prefixes           []string
	dedicatedGroupName string
	httpClient         *http.Client

	mu        sync.Mutex
	sentIDs   map[string]time.Time
}

type apiAskRequest struct {
	Query      string `json:"query"`
	TopK       int    `json:"top_k"`
	Synthesize bool   `json:"synthesize"`
}

type apiSearchHit struct {
	ChunkID        int64   `json:"chunk_id"`
	ChunkType      string  `json:"chunk_type"`
	ChatJID        string  `json:"chat_jid"`
	ChatName       string  `json:"chat_name"`
	FirstMessageID int64   `json:"first_message_id"`
	MediaID        *int64  `json:"media_id"`
	MediaType      string  `json:"media_type"`
	Timestamp      string  `json:"timestamp"`
	Snippet        string  `json:"snippet"`
	Score          float64 `json:"score"`
	DeepLink       string  `json:"deep_link"`
}

type apiAskResponse struct {
	Answer string         `json:"answer"`
	Hits   []apiSearchHit `json:"hits"`
}

func NewVaultBot(
	client *whatsmeow.Client,
	store *VaultStore,
	vaultAPIURL, mediaDir, tailscaleBaseURL string,
	prefixes []string,
	dedicatedGroupName string,
) *VaultBot {
	return &VaultBot{
		client:             client,
		store:              store,
		vaultAPIURL:        strings.TrimRight(vaultAPIURL, "/"),
		mediaDir:           mediaDir,
		tailscaleBaseURL:   strings.TrimRight(tailscaleBaseURL, "/"),
		prefixes:           prefixes,
		dedicatedGroupName: strings.TrimSpace(dedicatedGroupName),
		httpClient:         &http.Client{Timeout: 90 * time.Second},
		sentIDs:            make(map[string]time.Time),
	}
}

func (b *VaultBot) rememberSentID(id string) {
	if id == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.sentIDs[id] = now
	for k, ts := range b.sentIDs {
		if now.Sub(ts) > 10*time.Minute {
			delete(b.sentIDs, k)
		}
	}
}

func (b *VaultBot) isOwnBotEcho(waMsgID, body string) bool {
	if strings.HasPrefix(strings.TrimSpace(body), botReplyTag) {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	_, exists := b.sentIDs[waMsgID]
	return exists
}

// MaybeHandleCommand checks if a WhatsApp message in "Message Yourself" (or the dedicated
// private Vault group) is an Option C query, runs local AI search, and replies inside WhatsApp.
func (b *VaultBot) MaybeHandleCommand(
	ctx context.Context,
	chatJID types.JID,
	chatName string,
	isFromMe bool,
	waMsgID string,
	rawText string,
) bool {
	text := strings.TrimSpace(rawText)
	if text == "" || b.isOwnBotEcho(waMsgID, text) {
		return false
	}

	ownUser := ""
	if b.client.Store.ID != nil {
		ownUser = b.client.Store.ID.User
	}
	isSelfChat := ownUser != "" && chatJID.Server == types.DefaultUserServer && chatJID.User == ownUser
	isDedicatedGroup := b.dedicatedGroupName != "" &&
		chatJID.Server == types.GroupServer &&
		strings.EqualFold(strings.TrimSpace(chatName), b.dedicatedGroupName)

	// Security guard: ONLY respond in your own "Message Yourself" chat or your named private Vault group.
	if !isSelfChat && !isDedicatedGroup {
		return false
	}
	// Never let someone else in a group accidentally trigger your private archive search.
	if !isFromMe {
		return false
	}

	cmd, arg, matched := b.parseCommand(text, isDedicatedGroup)
	if !matched {
		return false
	}

	go func() {
		runCtx, cancel := context.WithTimeout(context.Background(), 95*time.Second)
		defer cancel()
		if err := b.execute(runCtx, chatJID, cmd, arg); err != nil {
			log.Printf("[bot] command %q failed: %v", cmd, err)
			b.sendReply(runCtx, chatJID, fmt.Sprintf("%s\n❌ Error: %v", botReplyTag, err))
		}
	}()
	return true
}

func (b *VaultBot) parseCommand(text string, treatBareAsAsk bool) (cmd, arg string, ok bool) {
	lower := strings.ToLower(text)
	for _, p := range b.prefixes {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		lp := strings.ToLower(p)
		if lower == lp {
			return lp, "", true
		}
		if strings.HasPrefix(lower, lp+" ") {
			return lp, strings.TrimSpace(text[len(p):]), true
		}
		// Allow "?what did Alex say" without space after '?'
		if lp == "?" && strings.HasPrefix(text, "?") && len(text) > 1 {
			return "?", strings.TrimSpace(text[1:]), true
		}
	}
	if treatBareAsAsk {
		return "!ask", text, true
	}
	return "", "", false
}

func (b *VaultBot) execute(ctx context.Context, chatJID types.JID, cmd, arg string) error {
	switch cmd {
	case "!help":
		b.sendReply(ctx, chatJID, fmt.Sprintf(
			"%s — Commands\n"+
				"• *? <question>* or *!ask <question>* — AI semantic search + answer (EmbeddingGemma 2)\n"+
				"• *!find <keywords>* — Fast hybrid search (no LLM summary)\n"+
				"• *!media <id>* — Re-send an archived photo/video/audio/PDF right into this chat\n"+
				"• *!stats* — Show Windows/Mac vault backup statistics\n"+
				"• Web Vault (Tailscale): %s",
			botReplyTag, b.tailscaleBaseURL,
		))
		return nil

	case "!stats":
		st, err := b.store.GetStats(ctx)
		if err != nil {
			return err
		}
		oldest, newest := "n/a", "n/a"
		if st.OldestMessage.Valid {
			oldest = st.OldestMessage.Time.Format("2006-01-02")
		}
		if st.NewestMessage.Valid {
			newest = st.NewestMessage.Time.Format("2006-01-02")
		}
		mb := float64(st.MediaBytes) / (1024 * 1024)
		b.sendReply(ctx, chatJID, fmt.Sprintf(
			"%s — Backup Stats\n"+
				"• Linked Accounts: *%d*\n"+
				"• Chats: *%d*\n"+
				"• Messages: *%d* (%s → %s)\n"+
				"• Archived Media: *%d* files (%.1f MB)\n"+
				"• AI Indexed Chunks: *%d*\n"+
				"• Browse over Tailscale: %s",
			botReplyTag, st.Accounts, st.Chats, st.Messages, oldest, newest,
			st.MediaFiles, mb, st.IndexedChunks, b.tailscaleBaseURL,
		))
		return nil

	case "!media":
		mediaID, err := strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
		if err != nil || mediaID <= 0 {
			b.sendReply(ctx, chatJID, fmt.Sprintf("%s\nUsage: *!media <id>* (use the ID shown in search results)", botReplyTag))
			return nil
		}
		m, err := b.store.GetMediaByID(ctx, mediaID)
		if err != nil {
			b.sendReply(ctx, chatJID, fmt.Sprintf("%s\nMedia #%d not found in local vault.", botReplyTag, mediaID))
			return nil
		}
		caption := fmt.Sprintf("%s Restored archived %s #%d (%s)", botReplyTag, m.MediaType, m.ID, m.FileName)
		sentID, err := SendStoredMedia(ctx, b.client, b.mediaDir, chatJID, m, caption)
		if err != nil {
			return err
		}
		b.rememberSentID(sentID)
		return nil

	case "?", "!ask", "!find":
		if strings.TrimSpace(arg) == "" {
			b.sendReply(ctx, chatJID, fmt.Sprintf("%s\nAsk a question, e.g.: *? what restaurant did Alex recommend*", botReplyTag))
			return nil
		}
		synthesize := cmd != "!find"
		resp, err := b.callVaultAsk(ctx, arg, 5, synthesize)
		if err != nil {
			return err
		}
		b.sendReply(ctx, chatJID, b.formatSearchReply(arg, resp))
		return nil
	}
	return nil
}

func (b *VaultBot) callVaultAsk(ctx context.Context, query string, topK int, synthesize bool) (*apiAskResponse, error) {
	payload, _ := json.Marshal(apiAskRequest{
		Query:      query,
		TopK:       topK,
		Synthesize: synthesize,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.vaultAPIURL+"/api/ask", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	res, err := b.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vault-api unreachable: %w", err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		return nil, fmt.Errorf("vault-api status %d: %s", res.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed apiAskResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode vault-api response: %w", err)
	}
	return &parsed, nil
}

func (b *VaultBot) formatSearchReply(query string, resp *apiAskResponse) string {
	var sb strings.Builder
	sb.WriteString(botReplyTag)
	sb.WriteString("\n")
	if resp.Answer != "" {
		sb.WriteString(strings.TrimSpace(resp.Answer))
		sb.WriteString("\n\n")
	}
	if len(resp.Hits) == 0 {
		sb.WriteString(fmt.Sprintf("No archived matches found for _%s_.", query))
		return sb.String()
	}

	sb.WriteString("*Top Matches:*\n")
	for i, hit := range resp.Hits {
		if i >= 5 {
			break
		}
		chatLabel := hit.ChatName
		if chatLabel == "" {
			chatLabel = hit.ChatJID
		}
		snippet := strings.ReplaceAll(strings.TrimSpace(hit.Snippet), "\n", " ")
		if len(snippet) > 140 {
			snippet = snippet[:137] + "..."
		}
		sb.WriteString(fmt.Sprintf("%d. *%s* (%s)\n   _%s_\n", i+1, chatLabel, hit.Timestamp, snippet))
		if hit.MediaID != nil && *hit.MediaID > 0 {
			sb.WriteString(fmt.Sprintf("   📎 Archived %s — reply *!media %d* to fetch here\n", hit.MediaType, *hit.MediaID))
		}
		if hit.DeepLink != "" {
			sb.WriteString(fmt.Sprintf("   🔗 %s\n", hit.DeepLink))
		}
	}
	return strings.TrimSpace(sb.String())
}

func (b *VaultBot) sendReply(ctx context.Context, target types.JID, text string) {
	resp, err := b.client.SendMessage(ctx, target, &waE2E.Message{
		Conversation: proto.String(text),
	})
	if err != nil {
		log.Printf("[bot] failed to send reply: %v", err)
		return
	}
	b.rememberSentID(resp.ID)
}
