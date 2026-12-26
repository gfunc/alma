package wecom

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

const (
	uploadChunkSize = 512 * 1024
	uploadMaxChunks = 100
	minUploadBytes  = 5
	maxUploadBytes  = 20 << 20

	imageMaxBytes = 10 << 20
	videoMaxBytes = 10 << 20
	voiceMaxBytes = 2 << 20

	maxMarkdownRunes = 4000

	downloadMaxBytes = 50 << 20
)

func chunkPlan(size int64) (chunks int, ok bool) {
	if size < minUploadBytes {
		return 0, false
	}
	chunks = int((size + uploadChunkSize - 1) / uploadChunkSize)
	return chunks, chunks <= uploadMaxChunks
}

func splitText(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	var out []string
	for text != "" {
		limit := runeCut(text, maxMarkdownRunes)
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

func openUploadFile(path string) (*os.File, int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, "", err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, "", err
	}
	name := filepath.Base(path)
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, 0, "", fmt.Errorf("WeCom: %s is not a regular file", name)
	}
	size := st.Size()
	if size < minUploadBytes {
		f.Close()
		return nil, 0, "", fmt.Errorf("WeCom: %s is too small: %d bytes, an upload takes at least %d bytes", name, size, minUploadBytes)
	}
	if size > maxUploadBytes {
		f.Close()
		return nil, 0, "", fmt.Errorf("WeCom: %s is too large: %d bytes exceeds the 20 MiB (20971520 bytes) media upload limit", name, size)
	}
	if _, ok := chunkPlan(size); !ok {
		f.Close()
		return nil, 0, "", fmt.Errorf("WeCom: %s is too large: too many upload chunks", name)
	}
	return f, size, mediaKind(path, size), nil
}

// uploadOpen runs chunked upload on an open file and finishes it,
// and returns its media id. One chunk is on the wire at a time: the
// gateway answers a crowd of them with system errors.
func (l *link) uploadOpen(ctx context.Context, c *session, f *os.File, path string, size int64, kind string) (string, error) {
	chunks, ok := chunkPlan(size)
	if !ok || size > maxUploadBytes {
		return "", fmt.Errorf("WeCom: %s is too large or too small for upload (%d bytes)", filepath.Base(path), size)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	h := md5.New()
	buf := make([]byte, uploadChunkSize)
	remaining := size
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n := int(min(int64(len(buf)), remaining))
		m, err := io.ReadFull(f, buf[:n])
		if m > 0 {
			_, _ = h.Write(buf[:m])
			remaining -= int64(m)
		}
		if err != nil {
			return "", fmt.Errorf("WeCom: reading file for md5: %w", err)
		}
	}
	sum := h.Sum(nil)

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	init, err := c.request(ctx, newReqID(cmdUploadInit), cmdUploadInit, map[string]any{
		"type": kind, "filename": filepath.Base(path),
		"total_size": size, "total_chunks": chunks, "md5": hex.EncodeToString(sum),
	})
	if err != nil {
		return "", fmt.Errorf("WeCom: the upload could not start: %w", err)
	}
	upID, _ := bodyOf(init)["upload_id"].(string)
	if upID == "" {
		return "", errors.New("WeCom: the upload's answer has no upload_id")
	}
	remaining = size
	for i := 0; i < chunks; i++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		want := int(min(int64(uploadChunkSize), remaining))
		m, err := io.ReadFull(f, buf[:want])
		if err != nil {
			return "", fmt.Errorf("WeCom: chunk %d of %d read: %w", i+1, chunks, err)
		}
		remaining -= int64(m)
		enc := make([]byte, base64.StdEncoding.EncodedLen(m))
		base64.StdEncoding.Encode(enc, buf[:m])
		if err := l.sendChunk(ctx, c, upID, i, string(enc)); err != nil {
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
			break
		}
	}
	return err
}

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
		sum := sha256.Sum256(data)
		p = filepath.Join(dir, strings.TrimSuffix(name, filepath.Ext(name))+"-"+hex.EncodeToString(sum[:4])+filepath.Ext(name))
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		return "", err
	}
	return p, nil
}
