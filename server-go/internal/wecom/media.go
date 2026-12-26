package wecom

// media.go is the media side: the text splitter (a long reply is several
// messages), the download of a file a user sent (the gateway serves it
// encrypted; the key is in the message), and the three-step chunked upload
// that precedes a file message.

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yetone/alma/server-go/internal/lazyre"
)

// Upload and media limits (the official document and the SDK's
// uploadMedia).
const (
	uploadChunkSize = 512 * 1024 // before Base64
	uploadMaxChunks = 100
	minUploadBytes  = 5

	imageMaxBytes = 10 << 20
	videoMaxBytes = 10 << 20
	voiceMaxBytes = 2 << 20

	// textChunkRunes is the most one text message holds (the plugin's
	// TEXT_CHUNK_LIMIT; 4000 runes are at most 16 000 bytes, under the
	// 20 480 a markdown message may carry).
	textChunkRunes = 4000

	downloadMaxBytes = 50 << 20
)

// chunkPlan is how many chunks of uploadChunkSize a file of size takes,
// and whether that is an upload at all.
func chunkPlan(size int64) (chunks int, ok bool) {
	if size < minUploadBytes {
		return 0, false
	}
	chunks = int((size + uploadChunkSize - 1) / uploadChunkSize)
	return chunks, chunks <= uploadMaxChunks
}

// splitText cuts text into messages of at most textChunkRunes runes, at a
// paragraph or a line break where there is one, never inside a rune, and
// keeping a fenced code block whole when it fits.
func splitText(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	var out []string
	for text != "" {
		limit := runeCut(text, textChunkRunes)
		if limit == len(text) {
			out = append(out, text)
			break
		}
		cut := strings.LastIndex(text[:limit], "\n\n")
		if cut < limit/2 {
			cut = strings.LastIndex(text[:limit], "\n")
		}
		if cut < limit/2 {
			cut = limit
		}
		head := strings.TrimRight(text[:cut], "\n ")
		rest := strings.TrimLeft(text[cut:], "\n ")
		// A fence left open is closed here and opened again there.
		if strings.Count(head, "```")%2 == 1 {
			head += "\n```"
			rest = "```\n" + rest
		}
		if head != "" {
			out = append(out, head)
		}
		text = rest
	}
	return out
}

// runeCut is the byte index just past text's n-th rune.
func runeCut(text string, n int) int {
	count := 0
	for i := range text {
		if count == n {
			return i
		}
		count++
	}
	return len(text)
}

// cutBytes is text's start, at most n bytes, cut at a rune's edge.
func cutBytes(text string, n int) string {
	if len(text) <= n {
		return text
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

var (
	reFilenameStar = lazyre.New(`(?i)filename\*=UTF-8''([^;\s]+)`)
	reFilename     = lazyre.New(`(?i)filename="?([^";\s]+)"?`)
)

// parseFilename is the file's name in a Content-Disposition header.
func parseFilename(cd string) string {
	if m := reFilenameStar.FindStringSubmatch(cd); m != nil {
		if name, err := url.PathUnescape(m[1]); err == nil {
			return name
		}
	}
	if m := reFilename.FindStringSubmatch(cd); m != nil {
		if name, err := url.PathUnescape(m[1]); err == nil {
			return name
		}
	}
	return ""
}

// safeName is a name fit for a file of ours: its last element, what a
// filename can do without replaced, and never empty, "." or "..".
func safeName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	var b strings.Builder
	for _, r := range name {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "." || out == ".." {
		out = ""
	}
	if strings.HasPrefix(out, ".") {
		out = "file" + out
	}
	if out == "" {
		return "file"
	}
	return cutBytes(out, 160)
}

// mediaKind is the upload type for a file: image, video, voice or file; an
// image or a video over its limit, and a voice that is not AMR or over its
// limit, go as a file (the plugin's media-uploader.ts).
func mediaKind(name string, size int64) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	switch ext {
	case "png", "jpg", "jpeg", "gif":
		if size <= imageMaxBytes {
			return "image"
		}
	case "mp4":
		if size <= videoMaxBytes {
			return "video"
		}
	case "amr":
		if size <= voiceMaxBytes {
			return "voice"
		}
	}
	return "file"
}

// decodeKey is the message's aeskey: Base64, padded or not (a real gateway
// once sent it without), and 32 bytes.
func decodeKey(aesKey string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(aesKey)
	if err != nil {
		if key, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(aesKey, "=")); err != nil {
			return nil, errors.New("WeCom: the aeskey is not Base64")
		}
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("WeCom: the aeskey is %d bytes, want 32", len(key))
	}
	return key, nil
}

// decryptAES undoes the gateway's encryption: AES-256-CBC, the key the
// Base64 aeskey decodes to, the IV the key's first 16 bytes, PKCS#7 padding
// to 32-byte blocks (the SDK's decryptFile).
func decryptAES(data []byte, aesKey string) ([]byte, error) {
	key, err := decodeKey(aesKey)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, errors.New("WeCom: the file is not a whole number of blocks")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, key[:16]).CryptBlocks(plain, data)
	pad := int(plain[len(plain)-1])
	if pad < 1 || pad > 32 || pad > len(plain) {
		return nil, errors.New("WeCom: the file's padding is broken")
	}
	for _, b := range plain[len(plain)-pad:] {
		if int(b) != pad {
			return nil, errors.New("WeCom: the file's padding is broken")
		}
	}
	return plain[:len(plain)-pad], nil
}

func bodyOf(f *frame) map[string]any {
	m, _ := f.Body.(map[string]any)
	return m
}

// upload sends a file in chunks of 512 KB — init (which names the file,
// its size and its MD5), each chunk under the upload's id, then finish —
// and returns its media id. One chunk is on the wire at a time: the
// gateway answers a crowd of them with system errors.
func (l *link) upload(ctx context.Context, c *session, path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	chunks, ok := chunkPlan(int64(len(raw)))
	if !ok {
		return "", fmt.Errorf("WeCom: %s cannot be uploaded: %d bytes make %d chunks, and an upload takes %d chunks of %d KB at least %d bytes",
			filepath.Base(path), len(raw), chunks, uploadMaxChunks, uploadChunkSize/1024, minUploadBytes)
	}
	sum := md5.Sum(raw)
	init, err := c.request(ctx, newReqID(cmdUploadInit), cmdUploadInit, map[string]any{
		"type": mediaKind(path, int64(len(raw))), "filename": filepath.Base(path),
		"total_size": len(raw), "total_chunks": chunks, "md5": hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return "", fmt.Errorf("WeCom: the upload could not start: %w", err)
	}
	upID, _ := bodyOf(init)["upload_id"].(string)
	if upID == "" {
		return "", errors.New("WeCom: the upload's answer has no upload_id")
	}
	for i := 0; i < chunks; i++ {
		part := raw[i*uploadChunkSize : min((i+1)*uploadChunkSize, len(raw))]
		err := l.sendChunk(ctx, c, upID, i, base64.StdEncoding.EncodeToString(part))
		if err != nil {
			return "", fmt.Errorf("WeCom: chunk %d of %d: %w", i+1, chunks, err)
		}
	}
	fin, err := c.request(ctx, newReqID(cmdUploadFinish), cmdUploadFinish, map[string]any{"upload_id": upID})
	if err != nil {
		return "", fmt.Errorf("WeCom: the upload could not finish: %w", err)
	}
	id, _ := bodyOf(fin)["media_id"].(string)
	if id == "" {
		return "", errors.New("WeCom: the upload's answer has no media_id")
	}
	return id, nil
}

// sendChunk is one chunk, twice more after a refusal (the SDK's retry).
func (l *link) sendChunk(ctx context.Context, c *session, upID string, index int, data string) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-l.s.clock.After(time.Duration(attempt) * 500 * time.Millisecond):
			}
		}
		_, err = c.request(ctx, newReqID(cmdUploadChunk), cmdUploadChunk,
			map[string]any{"upload_id": upID, "chunk_index": index, "base64_data": data})
		var ack *AckError
		if err == nil || !errors.As(err, &ack) {
			break // sent, or the connection is gone: no use trying again
		}
	}
	return err
}

// download fetches an encrypted file a user sent, decrypts it, and saves
// it under dir as the name the gateway gives it (fallback when it gives
// none); it returns the path.
func (l *link) download(ctx context.Context, u, aesKey, dir, fallback string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	client := l.s.cfg.HTTP()
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("WeCom: the file came back as %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, downloadMaxBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > downloadMaxBytes {
		return "", fmt.Errorf("WeCom: the file is over %d MB", downloadMaxBytes>>20)
	}
	if aesKey != "" {
		if data, err = decryptAES(data, aesKey); err != nil {
			return "", err
		}
	}
	name := safeName(parseFilename(resp.Header.Get("Content-Disposition")))
	if name == "file" && fallback != "" {
		name = safeName(fallback)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, name)
	if _, err := os.Stat(p); err == nil {
		// Another file of that name is there: this one keeps its own.
		sum := sha256.Sum256(data)
		p = filepath.Join(dir, strings.TrimSuffix(name, filepath.Ext(name))+"-"+hex.EncodeToString(sum[:4])+filepath.Ext(name))
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		return "", err
	}
	return p, nil
}
