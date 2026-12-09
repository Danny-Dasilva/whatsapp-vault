package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"mime"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

var unsafeFilenameChars = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

type MediaDescriptor struct {
	Downloadable whatsmeow.DownloadableMessage
	MediaType    string
	MimeType     string
	FileName     string
	ExpectedSize uint64
	Width        int
	Height       int
	DurationSec  int
}

// ExtractMedia pulls a downloadable media payload from a WhatsApp protobuf message, if present.
func ExtractMedia(m *waE2E.Message) *MediaDescriptor {
	if m == nil {
		return nil
	}
	if ep := m.GetEphemeralMessage(); ep != nil && ep.GetMessage() != nil {
		return ExtractMedia(ep.GetMessage())
	}
	if vo := m.GetViewOnceMessage(); vo != nil && vo.GetMessage() != nil {
		return ExtractMedia(vo.GetMessage())
	}
	if vo2 := m.GetViewOnceMessageV2(); vo2 != nil && vo2.GetMessage() != nil {
		return ExtractMedia(vo2.GetMessage())
	}
	if img := m.GetImageMessage(); img != nil {
		return &MediaDescriptor{
			Downloadable: img,
			MediaType:    "image",
			MimeType:     defaultStr(img.GetMimetype(), "image/jpeg"),
			ExpectedSize: img.GetFileLength(),
			Width:        int(img.GetWidth()),
			Height:       int(img.GetHeight()),
		}
	}
	if vid := m.GetVideoMessage(); vid != nil {
		return &MediaDescriptor{
			Downloadable: vid,
			MediaType:    "video",
			MimeType:     defaultStr(vid.GetMimetype(), "video/mp4"),
			ExpectedSize: vid.GetFileLength(),
			Width:        int(vid.GetWidth()),
			Height:       int(vid.GetHeight()),
			DurationSec:  int(vid.GetSeconds()),
		}
	}
	if aud := m.GetAudioMessage(); aud != nil {
		return &MediaDescriptor{
			Downloadable: aud,
			MediaType:    "audio",
			MimeType:     defaultStr(aud.GetMimetype(), "audio/ogg; codecs=opus"),
			ExpectedSize: aud.GetFileLength(),
			DurationSec:  int(aud.GetSeconds()),
		}
	}
	if doc := m.GetDocumentMessage(); doc != nil {
		return &MediaDescriptor{
			Downloadable: doc,
			MediaType:    "document",
			MimeType:     defaultStr(doc.GetMimetype(), "application/octet-stream"),
			FileName:     doc.GetFileName(),
			ExpectedSize: doc.GetFileLength(),
		}
	}
	if stk := m.GetStickerMessage(); stk != nil {
		return &MediaDescriptor{
			Downloadable: stk,
			MediaType:    "sticker",
			MimeType:     defaultStr(stk.GetMimetype(), "image/webp"),
			ExpectedSize: stk.GetFileLength(),
			Width:        int(stk.GetWidth()),
			Height:       int(stk.GetHeight()),
		}
	}
	return nil
}

// DownloadAndSave stores media under MEDIA_DIR using POSIX relative paths for Windows/macOS portability.
func DownloadAndSave(
	ctx context.Context,
	client *whatsmeow.Client,
	mediaRoot string,
	maxBytes int64,
	chatJID string,
	waMsgID string,
	ts time.Time,
	desc *MediaDescriptor,
) (*StoredMedia, error) {
	if desc == nil || desc.Downloadable == nil {
		return nil, nil
	}
	if maxBytes > 0 && desc.ExpectedSize > uint64(maxBytes) {
		return nil, fmt.Errorf("skipping %s (%d bytes > limit %d)", waMsgID, desc.ExpectedSize, maxBytes)
	}

	data, err := client.Download(ctx, desc.Downloadable)
	if err != nil {
		return nil, fmt.Errorf("download media: %w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("empty media payload")
	}

	sum := sha256.Sum256(data)
	hashHex := hex.EncodeToString(sum[:])

	chatHash := sha256.Sum256([]byte(chatJID))
	chatDir := hex.EncodeToString(chatHash[:6])

	ext := chooseExtension(desc.MimeType, desc.FileName, desc.MediaType)
	safeID := sanitizeName(waMsgID)
	if safeID == "" {
		safeID = hashHex[:16]
	}
	diskFileName := fmt.Sprintf("%s_%s%s", safeID, hashHex[:8], ext)

	relPosix := path.Join(
		ts.UTC().Format("2006"),
		ts.UTC().Format("01"),
		chatDir,
		diskFileName,
	)
	fullPath := filepath.Join(mediaRoot, filepath.FromSlash(relPosix))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir media dir: %w", err)
	}
	if err := os.WriteFile(fullPath, data, 0o644); err != nil {
		return nil, fmt.Errorf("write media file: %w", err)
	}

	displayName := desc.FileName
	if displayName == "" {
		displayName = diskFileName
	}

	return &StoredMedia{
		ChatJID:     chatJID,
		MediaType:   desc.MediaType,
		MimeType:    desc.MimeType,
		FileName:    displayName,
		RelPath:     relPosix,
		FileSize:    int64(len(data)),
		SHA256:      hashHex,
		Width:       desc.Width,
		Height:      desc.Height,
		DurationSec: desc.DurationSec,
	}, nil
}

// SendStoredMedia uploads an archived file from Windows/Mac disk back into WhatsApp on demand.
func SendStoredMedia(
	ctx context.Context,
	client *whatsmeow.Client,
	mediaRoot string,
	target types.JID,
	m *StoredMedia,
	caption string,
) (string, error) {
	fullPath := filepath.Join(mediaRoot, filepath.FromSlash(m.RelPath))
	data, err := os.ReadFile(fullPath)
	if err != nil {
		return "", fmt.Errorf("read archived file %s: %w", m.RelPath, err)
	}

	var waMediaType whatsmeow.MediaType
	switch m.MediaType {
	case "image", "sticker":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio":
		waMediaType = whatsmeow.MediaAudio
	default:
		waMediaType = whatsmeow.MediaDocument
	}

	up, err := client.Upload(ctx, data, waMediaType)
	if err != nil {
		return "", fmt.Errorf("upload media to whatsapp: %w", err)
	}

	mimeType := defaultStr(m.MimeType, "application/octet-stream")
	var msg *waE2E.Message

	switch m.MediaType {
	case "image", "sticker":
		msg = &waE2E.Message{
			ImageMessage: &waE2E.ImageMessage{
				Caption:       proto.String(caption),
				Mimetype:      proto.String(mimeType),
				URL:           proto.String(up.URL),
				DirectPath:    proto.String(up.DirectPath),
				MediaKey:      up.MediaKey,
				FileEncSHA256: up.FileEncSHA256,
				FileSHA256:    up.FileSHA256,
				FileLength:    proto.Uint64(uint64(len(data))),
			},
		}
	case "video":
		msg = &waE2E.Message{
			VideoMessage: &waE2E.VideoMessage{
				Caption:       proto.String(caption),
				Mimetype:      proto.String(mimeType),
				URL:           proto.String(up.URL),
				DirectPath:    proto.String(up.DirectPath),
				MediaKey:      up.MediaKey,
				FileEncSHA256: up.FileEncSHA256,
				FileSHA256:    up.FileSHA256,
				FileLength:    proto.Uint64(uint64(len(data))),
			},
		}
	case "audio":
		msg = &waE2E.Message{
			AudioMessage: &waE2E.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           proto.String(up.URL),
				DirectPath:    proto.String(up.DirectPath),
				MediaKey:      up.MediaKey,
				FileEncSHA256: up.FileEncSHA256,
				FileSHA256:    up.FileSHA256,
				FileLength:    proto.Uint64(uint64(len(data))),
				PTT:           proto.Bool(strings.Contains(mimeType, "ogg")),
			},
		}
	default:
		msg = &waE2E.Message{
			DocumentMessage: &waE2E.DocumentMessage{
				Title:         proto.String(m.FileName),
				FileName:      proto.String(m.FileName),
				Caption:       proto.String(caption),
				Mimetype:      proto.String(mimeType),
				URL:           proto.String(up.URL),
				DirectPath:    proto.String(up.DirectPath),
				MediaKey:      up.MediaKey,
				FileEncSHA256: up.FileEncSHA256,
				FileSHA256:    up.FileSHA256,
				FileLength:    proto.Uint64(uint64(len(data))),
			},
		}
	}

	resp, err := client.SendMessage(ctx, target, msg)
	if err != nil {
		return "", fmt.Errorf("send media message: %w", err)
	}
	return resp.ID, nil
}

func chooseExtension(mimeType, fileName, mediaType string) string {
	if ext := strings.ToLower(filepath.Ext(fileName)); ext != "" && len(ext) <= 10 {
		return ext
	}
	baseMime := strings.TrimSpace(strings.Split(mimeType, ";")[0])
	switch baseMime {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "video/mp4":
		return ".mp4"
	case "audio/ogg":
		return ".ogg"
	case "audio/mpeg":
		return ".mp3"
	case "audio/mp4":
		return ".m4a"
	case "application/pdf":
		return ".pdf"
	}
	if exts, err := mime.ExtensionsByType(baseMime); err == nil && len(exts) > 0 {
		return exts[0]
	}
	switch mediaType {
	case "image":
		return ".jpg"
	case "video":
		return ".mp4"
	case "audio":
		return ".ogg"
	case "sticker":
		return ".webp"
	default:
		return ".bin"
	}
}

func sanitizeName(s string) string {
	s = unsafeFilenameChars.ReplaceAllString(s, "_")
	if len(s) > 48 {
		return s[:48]
	}
	return s
}

func defaultStr(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}
