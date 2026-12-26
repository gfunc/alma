package wecom

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// The Node SDK's own decryptFile (index.esm.js) accepts this vector: the
// key is the Base64 aeskey, the IV the key's first 16 bytes, PKCS#7 to
// 32-byte blocks (made once with node v22 for this test).
const (
	vectorKeyB64    = "Aa7jR5UxPhofccyIoLxixSRyBifT8KVgnQa8mITY8L0="
	vectorPlainHex  = "e4bc81e4b89ae5beaee4bfa1205765436f6d20656e637279707465642066696c6520766563746f7220303132333435363738390a239f59ed55e737c77147cf55ad0c1b030b6d7ee748a7426952f9b852d5a935e5"
	vectorCipherB64 = "AuKCvJrHRedZftJbz1Xkt5Jwox67ZQtRT8qwgGZTAgcsiWbf1UK+lgR69SJFP14pUkg9JtgSWiGtJIaOIGNghkqhN9UZtLgdwS8pAMNKZhT/UzaSuCQUfs13jgkBYvlh"
)

// encryptForTest is the gateway's encryption, in the test's own words.
func encryptForTest(t *testing.T, plain, key []byte) []byte {
	t.Helper()
	pad := 32 - len(plain)%32
	data := append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, len(data))
	cipher.NewCBCEncrypter(block, key[:16]).CryptBlocks(out, data)
	return out
}

func TestDecryptAESMatchesTheNodeSDKVector(t *testing.T) {
	enc, err := base64.StdEncoding.DecodeString(vectorCipherB64)
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := hex.DecodeString(vectorPlainHex)
	got, err := decryptAES(enc, vectorKeyB64)
	if err != nil {
		t.Fatalf("decryptAES: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("decrypted %d bytes, want the SDK's %d-byte plaintext", len(got), len(plain))
	}
	// A real gateway once sent the aeskey without Base64 padding.
	if got, err = decryptAES(enc, strings.TrimRight(vectorKeyB64, "=")); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decryptAES with an unpadded aeskey: %v", err)
	}
}

func TestDecryptAESRefusesWhatItCannotRead(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	enc := encryptForTest(t, []byte("hello file"), key)
	keyB64 := base64.StdEncoding.EncodeToString(key)
	bad := append([]byte{}, enc...)
	bad[len(bad)-1] ^= 0xff // the padding byte no longer matches
	for name, in := range map[string][]byte{
		"nothing":        {},
		"not a block":    enc[:len(enc)-1],
		"broken padding": bad,
	} {
		if _, err := decryptAES(in, keyB64); err == nil {
			t.Errorf("decryptAES took %s input", name)
		}
	}
	for name, k := range map[string]string{
		"empty":       "",
		"not base64":  "%%% not base64 %%%",
		"a short key": base64.StdEncoding.EncodeToString(key[:16]),
	} {
		if _, err := decryptAES(enc, k); err == nil {
			t.Errorf("decryptAES took a key that is %s", name)
		}
	}
}

func TestParseFilename(t *testing.T) {
	for in, want := range map[string]string{
		`attachment; filename="../../evil.pdf"`:               "../../evil.pdf",
		`attachment; filename*=UTF-8''%E6%8A%A5%E5%91%8A.pdf`: "报告.pdf",
		`attachment; filename="report.pdf"`:                   "report.pdf",
		`inline; filename=report.pdf; size=12`:                "report.pdf",
		`attachment`:                                          "",
		"":                                                    "",
	} {
		if got := parseFilename(in); got != want {
			t.Errorf("parseFilename(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"../../evil.pdf": "evil.pdf",
		"..":             "file",
		"":               "file",
		`a/b\c.txt`:      "c.txt",
		"报告 2026.pdf":    "报告_2026.pdf",
		".hidden":        "file.hidden",
	} {
		if got := safeName(in); got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitText(t *testing.T) {
	cases := []struct {
		name, in string
		want     int
	}{
		{name: "nothing", in: "  \n", want: 0},
		{name: "short", in: "hello", want: 1},
		{name: "paragraphs", in: strings.Repeat("a", 3900) + "\n\n" + strings.Repeat("b", 3990) + "\n\n" + strings.Repeat("c", 100), want: 3},
		{name: "one long line", in: strings.Repeat("字", 9000), want: 3},
		{name: "emoji at the cut", in: strings.Repeat("x", 3998) + "🙂" + strings.Repeat("y", 10), want: 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := splitText(c.in)
			if len(got) != c.want {
				t.Fatalf("splitText made %d messages, want %d: %q", len(got), c.want, got)
			}
			var whole strings.Builder
			for i, m := range got {
				if n := len([]rune(m)); n > textChunkRunes {
					t.Errorf("message %d has %d runes, over %d", i, n, textChunkRunes)
				}
				if !utf8.ValidString(m) {
					t.Errorf("message %d is not valid UTF-8: %q", i, m)
				}
				whole.WriteString(m)
			}
			// In order and whole: the same runes, the line breaks of the
			// cuts aside.
			if stripBreaks(whole.String()) != stripBreaks(c.in) {
				t.Fatalf("the messages read back as %d runes, the text was %d", len([]rune(whole.String())), len([]rune(c.in)))
			}
		})
	}
	// A cut at a paragraph keeps each paragraph whole.
	paras := splitText(strings.Repeat("a", 3900) + "\n\n" + strings.Repeat("b", 3990) + "\n\n" + strings.Repeat("c", 100))
	if len(paras) != 3 || paras[0] != strings.Repeat("a", 3900) || paras[1] != strings.Repeat("b", 3990) || paras[2] != strings.Repeat("c", 100) {
		t.Fatalf("the paragraphs were cut open: %d messages", len(paras))
	}
	// A fenced block that fits is never cut open.
	fence := "intro\n\n```go\n" + strings.Repeat("x", 1500) + "\n```\n\n" + strings.Repeat("y", 3500)
	msgs := splitText(fence)
	if len(msgs) != 2 || !strings.Contains(msgs[0], "intro") || strings.Count(msgs[0], "```") != 2 || strings.Contains(msgs[1], "```") {
		t.Fatalf("the fence was cut: %q", msgs)
	}
}

// stripBreaks drops the line breaks a cut adds or takes.
func stripBreaks(s string) string { return strings.NewReplacer("\n", "", " ", "").Replace(s) }

func TestMediaKindDowngrades(t *testing.T) {
	mb := int64(1 << 20)
	for _, c := range []struct {
		name string
		size int64
		want string
	}{
		{"a.png", 5 * mb, "image"},
		{"a.PNG", 10 * mb, "image"},
		{"a.png", 10*mb + 1, "file"},
		{"b.mp4", 5 * mb, "video"},
		{"b.mp4", 10*mb + 1, "file"},
		{"c.amr", 1 * mb, "voice"},
		{"c.amr", 2*mb + 1, "file"},
		{"d.mp3", 1 * mb, "file"},
		{"e.pdf", 5 * mb, "file"},
		{"f.bin", 30 * mb, "file"},
		{"g", 12, "file"},
	} {
		if got := mediaKind(c.name, c.size); got != c.want {
			t.Errorf("mediaKind(%s, %d) = %s, want %s", c.name, c.size, got, c.want)
		}
	}
}

func TestChunkPlanStopsAtOneHundredChunks(t *testing.T) {
	kb512 := int64(512 * 1024)
	for _, c := range []struct {
		size   int64
		chunks int
		ok     bool
	}{
		{4, 0, false},
		{5, 1, true},
		{kb512, 1, true},
		{kb512 + 1, 2, true},
		{1200 * 1024, 3, true},
		{100 * kb512, 100, true},
		{100*kb512 + 1, 101, false},
		{60 << 20, 120, false},
	} {
		chunks, ok := chunkPlan(c.size)
		if chunks != c.chunks || ok != c.ok {
			t.Errorf("chunkPlan(%d) = %d, %v; want %d, %v", c.size, chunks, ok, c.chunks, c.ok)
		}
	}
}

func writeFile(t *testing.T, dir, name string, n int64) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, n)); err != nil {
		t.Fatal(err)
	}
	// The head is random, so a mix-up of two uploads shows.
	if n > 0 {
		head := make([]byte, min(n, 4096))
		if _, err := rand.Read(head); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt(head, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSendFileCaptionThenChunkedUploadThenMediaMessage(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	p := writeFile(t, t.TempDir(), "notes.bin", 1200*1024)
	raw, _ := os.ReadFile(p)
	sum := sha256.Sum256(raw)

	if err := r.s.SendFile(context.Background(), testOwner, p, "see attached"); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	r.g.Settle(cmdSend)
	var order []string
	for _, f := range r.g.frames {
		if f.F.CMD != cmdPing && f.F.CMD != cmdSubscribe {
			order = append(order, f.F.CMD)
		}
	}
	want := []string{cmdSend, cmdUploadInit, cmdUploadChunk, cmdUploadChunk, cmdUploadChunk, cmdUploadFinish, cmdSend}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("frames went out as %v, want %v", order, want)
	}

	inits := r.g.Frames(cmdUploadInit)
	if len(inits) != 1 {
		t.Fatalf("%d uploads, want 1", len(inits))
	}
	b := inits[0].Body()
	m := md5.Sum(raw)
	if b["type"] != "file" || b["filename"] != "notes.bin" || b["total_size"] != float64(len(raw)) || b["total_chunks"] != float64(3) || b["md5"] != hex.EncodeToString(m[:]) {
		t.Fatalf("upload init = %v", b)
	}
	chunks := r.g.Frames(cmdUploadChunk)
	idxs, joined := ChunkBytes(chunks)
	if len(idxs) != 3 || idxs[0] != 0 || idxs[1] != 1 || idxs[2] != 2 {
		t.Fatalf("chunk indexes %v, want 0 1 2", idxs)
	}
	for _, c := range chunks {
		raw, err := base64.StdEncoding.DecodeString(c.Str("base64_data"))
		if err != nil || len(raw) > uploadChunkSize {
			t.Errorf("chunk %v decodes to %d bytes (%v), over %d", c.Body()["chunk_index"], len(raw), err, uploadChunkSize)
		}
		if c.Body()["upload_id"] == "" {
			t.Errorf("chunk %v has no upload_id", c.Body()["chunk_index"])
		}
	}
	if got := sha256.Sum256(joined); got != sum {
		t.Errorf("the chunks reassemble to %x, the file is %x", got, sum)
	}

	sends := r.g.Frames(cmdSend)
	if len(sends) != 2 {
		t.Fatalf("%d sends, want the caption and the media", len(sends))
	}
	if md, _ := sends[0].Body()["markdown"].(map[string]any); sends[0].Str("chatid") != testOwner || md["content"] != "see attached" {
		t.Fatalf("caption = %s", sends[0].Raw)
	}
	mb := sends[1].Body()
	if file, _ := mb["file"].(map[string]any); mb["chatid"] != testOwner || mb["msgtype"] != "file" || file["media_id"] != "media-up1" {
		t.Fatalf("media message = %s", sends[1].Raw)
	}
}

func TestSendFileDowngradesAnOversizedImageAndRefusesWhatCannotUpload(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	ctx := context.Background()

	p := writeFile(t, t.TempDir(), "big.png", 10<<20+1)
	if err := r.s.SendFile(ctx, testOwner, p, ""); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	init := r.g.WaitFrames(t, cmdUploadInit, 1)[0]
	if init.Body()["type"] != "file" {
		t.Fatalf("a 10 MB + 1 image is uploaded as %v, want file", init.Body()["type"])
	}
	media := r.g.WaitFrames(t, cmdSend, 1)[0]
	if media.Body()["msgtype"] != "file" {
		t.Fatalf("an oversized image is sent as %v, want file", media.Body()["msgtype"])
	}

	// Over a hundred chunks: refused before anything is uploaded.
	huge := writeFile(t, t.TempDir(), "huge.bin", 100*512*1024+1)
	err := r.s.SendFile(ctx, testOwner, huge, "")
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "large") {
		t.Fatalf("SendFile of 50 MB + 1 = %v, want a too-large error", err)
	}
	if n := r.g.Count(cmdUploadInit); n != 1 {
		t.Fatalf("%d uploads, want the oversized one refused before uploading", n)
	}
	if err := r.s.SendFile(ctx, testOwner, filepath.Join(t.TempDir(), "missing.txt"), ""); err == nil {
		t.Fatal("SendFile of a missing file succeeded")
	}
}

// fileServer serves data encrypted under key, with the filename a real
// gateway hands out in Content-Disposition.
func fileServer(t *testing.T, plain, key []byte, disposition string) (url, aesKey string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", disposition)
		_, _ = w.Write(encryptForTest(t, plain, key))
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/download", base64.StdEncoding.EncodeToString(key)
}

func TestInboundFileIsDownloadedDecryptedAndKeptUnderTheDataDir(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	key := bytes.Repeat([]byte{9}, 32)
	plain := []byte("%PDF-1.4 the user's file\n")
	url, aesKey := fileServer(t, plain, key, `attachment; filename="../../evil.pdf"`)

	r.g.Push(t, map[string]any{"msgid": "f1", "chattype": "single", "from": map[string]any{"userid": testOwner},
		"msgtype": "file", "file": map[string]any{"url": url, "aeskey": aesKey}})
	d := r.gen(t)
	parts, _ := d["userMessage"].(map[string]any)["parts"].([]any)
	text, _ := parts[0].(map[string]any)["text"].(string)
	path := strings.TrimSuffix(strings.TrimPrefix(text, "[The user sent a file: "), "]")
	if path == text || !strings.HasPrefix(path, filepath.Join(r.data, "wecom", "downloads")+string(filepath.Separator)) {
		t.Fatalf("the turn's text = %q, want a path under the download directory", text)
	}
	if filepath.Base(path) != "evil.pdf" {
		t.Errorf("saved as %s, want the name without its directories", filepath.Base(path))
	}
	if strings.Contains(path, "..") {
		t.Errorf("saved under %s, which climbs out of the data directory", path)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("the saved file = %d bytes, %v; want the %d decrypted bytes", len(got), err, len(plain))
	}
	// A message that was turned away downloads nothing.
	r.setSettings(wecomJSON(map[string]any{"allowedUserIds": []string{}}))
	r.apply(t)
	r.waitState(t, StateConnected)
	r.g.Push(t, map[string]any{"msgid": "f2", "chattype": "single", "from": map[string]any{"userid": testOwner},
		"msgtype": "file", "file": map[string]any{"url": url, "aeskey": aesKey}})
	time.Sleep(50 * time.Millisecond)
	if n := len(r.th.Frames("generate_response")); n != 1 {
		t.Fatalf("%d turns, want the second message turned away", n)
	}
}

func TestInboundImageVoiceAndMixedMessagesReachTheTurn(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	key := bytes.Repeat([]byte{3}, 32)
	png := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), bytes.Repeat([]byte{0}, 600)...)
	url, aesKey := fileServer(t, png, key, `inline; filename="shot.png"`)

	// An image alone is a picture part.
	r.g.Push(t, map[string]any{"msgid": "i1", "chattype": "single", "from": map[string]any{"userid": testOwner},
		"msgtype": "image", "image": map[string]any{"url": url, "aeskey": aesKey}})
	d := r.gen(t)
	parts, _ := d["userMessage"].(map[string]any)["parts"].([]any)
	if len(parts) != 2 {
		t.Fatalf("image message parts = %v, want a text and a picture", parts)
	}
	pic, _ := parts[1].(map[string]any)
	dataURL, _ := pic["url"].(string)
	if pic["type"] != "file" || pic["mediaType"] != "image/png" || !strings.HasPrefix(dataURL, "data:image/png;base64,") {
		t.Fatalf("picture part = %.60s…", dataURL)
	}
	if b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(dataURL, "data:image/png;base64,")); err != nil || !bytes.Equal(b, png) {
		t.Fatalf("the picture part carries %d bytes, %v", len(b), err)
	}
	r.complete(t, r.threadID(t, d), "a1", "a screenshot")
	r.g.WaitFrames(t, cmdRespond, 2)

	// A voice message is its transcript.
	r.g.Push(t, map[string]any{"msgid": "v1", "chattype": "single", "from": map[string]any{"userid": testOwner},
		"msgtype": "voice", "voice": map[string]any{"content": "please remind me tomorrow"}})
	if d := r.gen(t); d["userMessage"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"] != "please remind me tomorrow" {
		t.Fatalf("voice message text = %v", d["userMessage"])
	}
	r.complete(t, r.threadID(t, d), "a2", "ok")
	r.g.WaitFrames(t, cmdRespond, 3)

	// A mixed message is its texts, and its pictures are attached.
	r.g.Push(t, map[string]any{"msgid": "x1", "chattype": "single", "from": map[string]any{"userid": testOwner},
		"msgtype": "mixed", "mixed": map[string]any{"msg_item": []any{
			map[string]any{"msgtype": "text", "text": map[string]any{"content": "what is"}},
			map[string]any{"msgtype": "image", "image": map[string]any{"url": url, "aeskey": aesKey}},
			map[string]any{"msgtype": "text", "text": map[string]any{"content": "in this picture?"}},
		}}})
	d = r.gen(t)
	parts, _ = d["userMessage"].(map[string]any)["parts"].([]any)
	if len(parts) != 2 || parts[0].(map[string]any)["text"] != "what is\nin this picture?" || parts[1].(map[string]any)["type"] != "file" {
		t.Fatalf("mixed message parts = %v", d["userMessage"])
	}
}

func TestCronSendSplitsALongReportInOrderAndPacesIt(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	ctx := context.Background()

	// 10 504 runes: three messages at least, the paragraphs kept whole where
	// they fit.
	text := strings.Repeat("段落", 2000) + "\n\n" + strings.Repeat("x", 4500) + "\n\n🙂" + strings.Repeat("é", 3999)
	if err := r.s.CronSend(ctx, testOwner, text); err != nil {
		t.Fatalf("CronSend: %v", err)
	}
	sends := r.g.WaitFrames(t, cmdSend, 3)
	r.g.Settle(cmdSend)
	sends = r.g.Frames(cmdSend)
	var whole strings.Builder
	for i, f := range sends {
		b := f.Body()
		md, _ := b["markdown"].(map[string]any)
		content, _ := md["content"].(string)
		if b["chatid"] != testOwner || b["msgtype"] != "markdown" {
			t.Fatalf("send %d = %s", i, f.Raw)
		}
		if len([]rune(content)) > textChunkRunes || !utf8.ValidString(content) {
			t.Errorf("send %d has %d runes or a broken one", i, len([]rune(content)))
		}
		whole.WriteString(content)
	}
	if len(sends) < 3 || stripBreaks(whole.String()) != stripBreaks(text) || !strings.HasPrefix(whole.String(), "段落") || !strings.HasSuffix(whole.String(), "é") {
		t.Fatalf("%d messages; they read back as %d runes of the %d sent", len(sends), len([]rune(whole.String())), len([]rune(text)))
	}
}

func TestASendBiggerThanAMinuteIsPaced(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	ctx := context.Background()
	// Thirty-two messages where a minute holds thirty: two wait for a token.
	long := strings.Repeat(strings.Repeat("y", 3999)+"\n\n", 32)
	done := make(chan error, 1)
	go func() { done <- r.s.CronSend(ctx, testOwner, long) }()
	r.g.WaitFrames(t, cmdSend, 30)
	r.g.Settle(cmdSend)
	if n := r.g.Count(cmdSend); n != 30 {
		t.Fatalf("%d sends before any wait, want the 30 a minute holds", n)
	}
	r.fc.waitArmed(t, 3*time.Second)
	r.fc.Advance(2 * time.Second)
	r.g.WaitFrames(t, cmdSend, 31)
	r.g.Settle(cmdSend)
	if n := r.g.Count(cmdSend); n != 31 {
		t.Fatalf("%d sends after one token, want 31", n)
	}
	r.fc.Advance(2 * time.Second)
	r.g.WaitFrames(t, cmdSend, 32)
	if err := <-done; err != nil {
		t.Fatalf("CronSend: %v", err)
	}
	var all strings.Builder
	for _, f := range r.g.Frames(cmdSend) {
		all.WriteString(f.Body()["markdown"].(map[string]any)["content"].(string))
		all.WriteString("\n\n")
	}
	if all.String() != long {
		t.Fatalf("the 32 pieces do not read back as the text")
	}
}

func TestProactiveRefusalIsAnErrorWithoutTheSecret(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	r.g.FailAfter(cmdSend, 0, 60020, "the user never wrote to this bot (secret "+testSecret+")")
	err := r.s.CronSend(context.Background(), testOwner, "morning")
	var ack *AckError
	if !errors.As(err, &ack) || ack.Code != 60020 {
		t.Fatalf("CronSend = %v, want the gateway's 60020", err)
	}
	if strings.Contains(err.Error(), testSecret) || strings.Contains(r.s.Status().LastError, testSecret) || strings.Contains(r.logs.String(), testSecret) {
		t.Errorf("the secret leaked into the error %q, the status %q or the logs:\n%s", err, r.s.Status().LastError, r.logs.String())
	}
}

func TestSendsNeedAConnection(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	ctx := context.Background()
	for name, send := range map[string]func() error{
		"CronSend": func() error { return r.s.CronSend(ctx, testOwner, "hi") },
		"SendText": func() error { return r.s.SendText(ctx, testOwner, "hi") },
	} {
		if err := send(); err == nil {
			t.Errorf("%s on a stopped bot succeeded", name)
		}
	}
	if d, _, _ := r.g.Stats(); d != 0 {
		t.Fatalf("%d dials for a send on a stopped bot", d)
	}
}

func TestFilesNamedInAnAnswerAreSentAsMedia(t *testing.T) {
	r := newRig(t, rootJSON(wecomJSON(nil)))
	r.start(t)
	p := writeFile(t, t.TempDir(), "report.pdf", 2048)
	r.g.Push(t, dm(testOwner, "m1", "make me a report"))
	d := r.gen(t)
	r.complete(t, r.threadID(t, d), "a1", "Here it is: `"+p+"`\n\nEnjoy.")
	fin := r.g.WaitFrames(t, cmdRespond, 2)[1]
	content, _ := streamOf(t, fin)["content"].(string)
	if strings.Contains(content, p) || !strings.Contains(content, "Here it is") || !strings.Contains(content, "Enjoy.") {
		t.Fatalf("final frame = %q, want the path taken out and the rest kept", content)
	}
	r.g.WaitFrames(t, cmdUploadInit, 1)
	r.g.WaitFrames(t, cmdUploadFinish, 1)
	media := r.g.WaitFrames(t, cmdSend, 1)[0]
	if file, _ := media.Body()["file"].(map[string]any); media.Body()["msgtype"] != "file" || file["media_id"] != "media-up1" {
		t.Fatalf("media message = %s", media.Raw)
	}
	init := r.g.Frames(cmdUploadInit)[0]
	if init.Body()["filename"] != "report.pdf" {
		t.Fatalf("upload init = %s", init.Raw)
	}
}
