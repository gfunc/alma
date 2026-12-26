package openviking_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLiveClientEnvGuard(t *testing.T) {
	tmp := t.TempDir()
	goodEnvFile := filepath.Join(tmp, "client.env")
	if err := os.WriteFile(goodEnvFile, []byte("ALMA_TEST_OV_URL=http://127.0.0.1:19998\nALMA_TEST_OV_API_KEY=key-from-env-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		env        map[string]string
		expect     string
		wantSubstr string
	}{
		{"no OV env vars skips cleanly", map[string]string{}, "skip", ""},
		{"unreadable explicit env file fatals", map[string]string{
			"ALMA_TEST_OV_ENV_FILE": filepath.Join(tmp, "does-not-exist.env"),
		}, "fatal", "ALMA_TEST_OV_ENV_FILE"},
		{"URL without key fatals", map[string]string{
			"ALMA_TEST_OV_URL": "http://127.0.0.1:19998",
		}, "fatal", "ALMA_TEST_OV_API_KEY"},
		{"key without URL fatals", map[string]string{
			"ALMA_TEST_OV_API_KEY": "some-key",
		}, "fatal", "ALMA_TEST_OV_URL"},
		{"leading-zero production port 01933 fatals", map[string]string{
			"ALMA_TEST_OV_URL":     "http://127.0.0.1:01933",
			"ALMA_TEST_OV_API_KEY": "some-key",
		}, "fatal", "1933"},
		{"env file complete works", map[string]string{
			"ALMA_TEST_OV_ENV_FILE": goodEnvFile,
		}, "ok", ""},
		{"explicit URL and key work", map[string]string{
			"ALMA_TEST_OV_URL":     "http://127.0.0.1:19998",
			"ALMA_TEST_OV_API_KEY": "explicit-key",
		}, "ok", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := []string{
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + os.Getenv("HOME"),
				"ALMA_GUARD_EXPECT=" + tc.expect,
			}
			for k, v := range tc.env {
				env = append(env, k+"="+v)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestLiveClientEnvGuardHelper$", "-test.v")
			cmd.Env = env
			outBytes, err := cmd.CombinedOutput()
			out := string(outBytes)
			switch tc.expect {
			case "skip":
				if err != nil || !strings.Contains(out, "--- SKIP") {
					t.Fatalf("expected clean skip (exit 0, --- SKIP), got err=%v output:\n%s", err, out)
				}
			case "fatal":
				if err == nil || !strings.Contains(out, "--- FAIL") || strings.Contains(out, "--- SKIP") {
					t.Fatalf("expected fatal failure (non-zero exit, --- FAIL, no --- SKIP), got err=%v output:\n%s", err, out)
				}
				if strings.Contains(out, "liveClient returned without failing") {
					t.Fatalf("liveClient returned normally instead of t.Fatal:\n%s", out)
				}
				if tc.wantSubstr != "" && !strings.Contains(out, tc.wantSubstr) {
					t.Fatalf("fatal output missing expected reason substring %q:\n%s", tc.wantSubstr, out)
				}
			case "ok":
				if err != nil || !strings.Contains(out, "--- PASS") || strings.Contains(out, "--- SKIP") {
					t.Fatalf("expected liveClient success (exit 0, --- PASS), got err=%v output:\n%s", err, out)
				}
			}
		})
	}
}

func TestLiveClientEnvGuardHelper(t *testing.T) {
	expect := os.Getenv("ALMA_GUARD_EXPECT")
	if expect == "" {
		t.Setenv("ALMA_TEST_OV_ENV_FILE", "")
		t.Setenv("ALMA_TEST_OV_URL", "http://127.0.0.1:19998")
		t.Setenv("ALMA_TEST_OV_API_KEY", "in-process-key")
		c, rawURL, key := liveClient(t)
		if c == nil || rawURL != "http://127.0.0.1:19998" || key != "in-process-key" {
			t.Fatalf("in-process liveClient = (%v, %q, %q), want configured values", c, rawURL, key)
		}
		return
	}
	c, rawURL, key := liveClient(t)
	if expect == "ok" {
		if c == nil || rawURL == "" || key == "" {
			t.Fatalf("liveClient returned empty values for ok expectation: c=%v rawURL=%q keyLen=%d", c, rawURL, len(key))
		}
		return
	}
	t.Fatalf("liveClient returned without failing, expected %s (c=%v rawURL=%q keyLen=%d)", expect, c, rawURL, len(key))
}
