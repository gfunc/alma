package openviking_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func ovScriptPath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "..", "scripts", "ov-test-docker.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("script not found at %s: %v", p, err)
	}
	return p
}

func scriptEnv(overrides map[string]string) []string {
	out := make([]string, 0, len(os.Environ())+len(overrides))
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "ALMA_OV_TEST_ROOT_DIR" {
			continue
		}
		if _, replaced := overrides[k]; replaced {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func runScript(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	script := ovScriptPath(t)
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func assertNoScriptContainer(t *testing.T, name string) {
	t.Helper()
	out, err := exec.Command("docker", "ps", "-aq", "--filter", "name=^/alma-ov-test-"+name+"$").CombinedOutput()
	if err != nil {
		t.Fatalf("docker ps failed: %v (%s)", err, string(out))
	}
	if len(bytes.TrimSpace(out)) != 0 {
		t.Errorf("container alma-ov-test-%s exists (%s), want none", name, strings.TrimSpace(string(out)))
	}
}

func backstopClean(t *testing.T, script string, name, root string) {
	t.Helper()
	t.Cleanup(func() {
		envDefault := scriptEnv(nil)
		cmd := exec.Command("bash", script, "clean", name)
		cmd.Env = envDefault
		_ = cmd.Run()
		if root != "" {
			cmd2 := exec.Command("bash", script, "clean", name)
			cmd2.Env = scriptEnv(map[string]string{"ALMA_OV_TEST_ROOT_DIR": root})
			_ = cmd2.Run()
		}
		_ = exec.Command("docker", "rm", "-f", "alma-ov-test-"+name).Run()
	})
}

func TestDockerScriptSyntax(t *testing.T) {
	cmd := exec.Command("bash", "-n", ovScriptPath(t))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bash -n failed: %v: %s", err, string(out))
	}
}

func TestDockerScriptPortValidation(t *testing.T) {
	script := ovScriptPath(t)
	snippet := `
source "$1" || exit 90
fail=0
for good in 19331 1024 65535; do
  out=$(normalize_port "$good") || { echo "expected valid port for $good" >&2; fail=1; }
  if [ "$out" != "$good" ]; then
    echo "normalize_port $good returned '$out'" >&2
    fail=1
  fi
done
for bad in 01933 1933 1023 65536 abc ""; do
  if normalize_port "$bad" >/dev/null 2>&1; then
    echo "expected rejection for port '$bad' but it was accepted" >&2
    fail=1
  fi
done
exit $fail
`
	cmd := exec.Command("bash", "-c", snippet, "bash", script)
	cmd.Env = scriptEnv(nil)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("normalize_port validation failed: %v\n%s", err, string(out))
	}
}

func TestDockerScriptSymlinkInstanceRejected(t *testing.T) {
	script := ovScriptPath(t)
	parent := t.TempDir()
	root := filepath.Join(parent, "instances")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(parent, "victim")
	if err := os.MkdirAll(filepath.Join(victim, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	confBytes := []byte(`{"server":{"root_api_key":"VICTIM-SENTINEL-UNCHANGED"}}`)
	if err := os.WriteFile(filepath.Join(victim, "ov.conf"), confBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	keepBytes := []byte("keep-me-unchanged")
	if err := os.WriteFile(filepath.Join(victim, "data", "keep.txt"), keepBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	name := "b0syn" + randHex(4)
	instLink := filepath.Join(root, name)
	if err := os.Symlink(victim, instLink); err != nil {
		t.Fatal(err)
	}
	backstopClean(t, script, name, root)

	env := scriptEnv(map[string]string{"ALMA_OV_TEST_ROOT_DIR": root})
	out, err := runScript(t, env, "start", name)
	assertNoScriptContainer(t, name)

	gotConf, rerr := os.ReadFile(filepath.Join(victim, "ov.conf"))
	if rerr != nil || !bytes.Equal(gotConf, confBytes) {
		t.Fatalf("victim ov.conf changed or unreadable: err=%v content=%q", rerr, string(gotConf))
	}
	gotKeep, rerr := os.ReadFile(filepath.Join(victim, "data", "keep.txt"))
	if rerr != nil || !bytes.Equal(gotKeep, keepBytes) {
		t.Fatalf("victim data/keep.txt changed or unreadable: err=%v", rerr)
	}
	vEntries, _ := os.ReadDir(victim)
	if len(vEntries) != 2 {
		t.Fatalf("victim dir has unexpected files written: %v", vEntries)
	}
	if err == nil {
		t.Fatalf("start %s through symlinked instance dir succeeded (exit 0), want refusal; output=%s", name, out)
	}
}

func TestDockerScriptDataSymlinkRejected(t *testing.T) {
	script := ovScriptPath(t)
	root := filepath.Join(t.TempDir(), "instances")
	name := "b0dsyn" + randHex(4)
	inst := filepath.Join(root, name)
	if err := os.MkdirAll(inst, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf("name=%s\nuid=%d\naccount=alma-test\n", name, os.Getuid())
	if err := os.WriteFile(filepath.Join(inst, ".alma-ov-test-instance"), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	victimData := filepath.Join(t.TempDir(), "victim-data")
	if err := os.MkdirAll(victimData, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(victimData, "keep.txt"), []byte("sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimData, filepath.Join(inst, "data")); err != nil {
		t.Fatal(err)
	}
	backstopClean(t, script, name, root)

	env := scriptEnv(map[string]string{"ALMA_OV_TEST_ROOT_DIR": root})
	out, err := runScript(t, env, "start", name)
	assertNoScriptContainer(t, name)

	if got, rerr := os.ReadFile(filepath.Join(victimData, "keep.txt")); rerr != nil || string(got) != "sentinel" {
		t.Fatalf("victim data dir touched: %q %v", string(got), rerr)
	}
	vEntries, _ := os.ReadDir(victimData)
	if len(vEntries) != 1 {
		t.Fatalf("victim data dir gained files: %v", vEntries)
	}
	if _, serr := os.Stat(filepath.Join(inst, "ov.conf")); serr == nil {
		t.Errorf("ov.conf written into instance with symlinked data dir before refusal")
	}
	if err == nil {
		t.Fatalf("start %s with symlinked data subdir succeeded (exit 0), want refusal; output=%s", name, out)
	}
}

func TestDockerScriptUnmarkedDirectoryRejected(t *testing.T) {
	script := ovScriptPath(t)
	root := filepath.Join(t.TempDir(), "instances")
	name := "b0unmk" + randHex(4)
	inst := filepath.Join(root, name)
	if err := os.MkdirAll(inst, 0o700); err != nil {
		t.Fatal(err)
	}
	precious := []byte("precious-unrelated-user-file")
	if err := os.WriteFile(filepath.Join(inst, "precious.txt"), precious, 0o600); err != nil {
		t.Fatal(err)
	}
	backstopClean(t, script, name, root)

	env := scriptEnv(map[string]string{"ALMA_OV_TEST_ROOT_DIR": root})
	out, err := runScript(t, env, "start", name)
	assertNoScriptContainer(t, name)

	if got, rerr := os.ReadFile(filepath.Join(inst, "precious.txt")); rerr != nil || !bytes.Equal(got, precious) {
		t.Fatalf("unmarked directory precious.txt modified: %q %v", string(got), rerr)
	}
	entries, _ := os.ReadDir(inst)
	if len(entries) != 1 || entries[0].Name() != "precious.txt" {
		t.Fatalf("unmarked directory gained files (script overwrote unknown dir): %v", entries)
	}
	if err == nil {
		t.Fatalf("start %s on unmarked existing directory succeeded (exit 0), want refusal; output=%s", name, out)
	}
}

func TestDockerScriptRootSymlinkRejected(t *testing.T) {
	script := ovScriptPath(t)
	parent := t.TempDir()
	realRoot := filepath.Join(parent, "real-root")
	if err := os.MkdirAll(realRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(parent, "link-root")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Fatal(err)
	}
	name := "b0rsyn" + randHex(4)
	backstopClean(t, script, name, linkRoot)

	env := scriptEnv(map[string]string{"ALMA_OV_TEST_ROOT_DIR": linkRoot})
	out, err := runScript(t, env, "start", name)
	assertNoScriptContainer(t, name)

	entries, _ := os.ReadDir(realRoot)
	if len(entries) != 0 {
		t.Fatalf("symlinked ROOT_DIR target received writes: %v", entries)
	}
	if err == nil {
		t.Fatalf("start %s with symlinked ALMA_OV_TEST_ROOT_DIR succeeded (exit 0), want refusal; output=%s", name, out)
	}
}

func TestDockerScriptCleanRefusesSymlinkInstance(t *testing.T) {
	root := filepath.Join(t.TempDir(), "instances")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.MkdirAll(filepath.Join(victim, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(victim, "data", "keep.txt"), []byte("sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	name := "b0csyn" + randHex(4)
	if err := os.Symlink(victim, filepath.Join(root, name)); err != nil {
		t.Fatal(err)
	}

	env := scriptEnv(map[string]string{"ALMA_OV_TEST_ROOT_DIR": root})
	out, err := runScript(t, env, "clean", name)
	if err == nil {
		t.Fatalf("clean on symlinked instance dir exited 0, want refusal; output=%s", out)
	}
	if got, rerr := os.ReadFile(filepath.Join(victim, "data", "keep.txt")); rerr != nil || string(got) != "sentinel" {
		t.Fatalf("clean followed symlink and touched victim data: %q %v", string(got), rerr)
	}
	if _, serr := os.Lstat(filepath.Join(root, name)); serr != nil {
		t.Fatalf("symlink itself removed unexpectedly: %v", serr)
	}
}
