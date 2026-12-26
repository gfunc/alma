package persona

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkPersonaLoadLocal(b *testing.B) {
	home := b.TempDir()
	cfg := filepath.Join(home, ".config", "alma")
	ws := b.TempDir()
	files := map[string]string{
		filepath.Join(cfg, "USER.md"):                 "---\nname: BenchOwner\n---\nPrefers concise answers and Go.\n",
		filepath.Join(cfg, "SOUL.md"):                 "我住在本地 Linux 里。Keep replies direct.\n",
		filepath.Join(cfg, "SECURITY.md"):             "Never expose secrets.\n",
		filepath.Join(cfg, "MEMORY.md"):               "Project Alma uses Go for the primary server and MyGo for UI.\n",
		filepath.Join(cfg, "memory", "2026-12-26.md"): "Worked on OpenViking client foundation.\n",
		filepath.Join(cfg, "memory", "2026-12-25.md"): "Reviewed memory architecture.\n",
		filepath.Join(ws, "USER.md"):                  "Workspace notes for benchmark.\n",
	}
	for p, content := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	oldH, oldN := homeDir, nowFn
	homeDir = func() (string, error) { return home, nil }
	nowFn = func() time.Time { return time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC) }
	b.Cleanup(func() { homeDir, nowFn = oldH, oldN })

	req := Request{
		WorkspacePath: ws,
		Today:         "2026-12-26",
		Yesterday:     "2026-12-25",
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c, err := Load(req)
		if err != nil {
			b.Fatal(err)
		}
		if c.UserContext == "" || c.FileMemoryContext == "" || c.SoulContext == "" {
			b.Fatalf("unexpected persona context: %+v", c)
		}
	}
}
