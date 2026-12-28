package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Two jobs on one task: the conversation stays, everything vibecast writes is renewed.
func TestCodexPrepareKeepsConversationAcrossJobs(t *testing.T) {
	real, state := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", real)
	auth := filepath.Join(real, "auth.json")
	if err := os.WriteFile(auth, []byte(`{"k":"v"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	prepare := func(bin string) string {
		t.Helper()
		env, err := codexAdapter{}.Prepare(PrepareInput{BaseDir: t.TempDir(), StateDir: state, VibecastBin: bin})
		if err != nil {
			t.Fatal(err)
		}
		return env["CODEX_HOME"]
	}

	first := prepare("/one/vibecast")
	rollout := filepath.Join(first, "sessions", "rollout.jsonl")
	if err := os.MkdirAll(filepath.Dir(rollout), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rollout, []byte("remembered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(auth); err != nil {
		t.Fatal(err)
	}

	second := prepare("/two/vibecast")
	if second != first {
		t.Fatalf("home moved: %s then %s", first, second)
	}
	if got, _ := os.ReadFile(rollout); string(got) != "remembered" {
		t.Fatalf("conversation lost: %q", got)
	}
	for _, name := range []string{"config.toml", "hooks.json"} {
		got, _ := os.ReadFile(filepath.Join(second, name))
		if !strings.Contains(string(got), "/two/vibecast") || strings.Contains(string(got), "/one/vibecast") {
			t.Errorf("%s was not renewed: %s", name, got)
		}
	}
	if _, err := os.Stat(filepath.Join(second, "auth.json")); !os.IsNotExist(err) {
		t.Error("a removed login is still in the kept home")
	}
}
