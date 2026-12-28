package hooks

import (
	"os/exec"
	"testing"

	"github.com/pksorensen/vibecast/internal/util"
)

func TestTurnEndCarriesTheAnswerAndTheCommit(t *testing.T) {
	dir := t.TempDir()
	p := turnEndPayload(dir, "It is 42.\n\nBecause.")
	if p["conclusion"] != "success" || p["message"] != "It is 42.\n\nBecause." {
		t.Fatalf("payload = %v", p)
	}
	if _, ok := p["gitCommit"]; ok {
		t.Errorf("a folder without git reported a commit: %v", p)
	}

	for _, args := range [][]string{
		{"init", "-q", "-b", "work"},
		{"-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "-q", "--allow-empty", "-m", "x"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if p = turnEndPayload(dir, "x"); len(p["gitCommit"]) != 40 || p["gitBranch"] != "work" {
		t.Errorf("payload = %v", p)
	}
}

func TestOnlyAJobEndsWithItsTurn(t *testing.T) {
	t.Setenv("AGENTICS_END_WITH_TURN", "1")
	t.Setenv("AGENTICS_JOB_MODE", "")
	if util.EndsWithTurn() {
		t.Error("an interactive broadcast must never end with a turn")
	}
	t.Setenv("AGENTICS_JOB_MODE", "1")
	if !util.EndsWithTurn() {
		t.Error("a one-turn job must end with its turn")
	}
}

func TestFinalAnswerPrefersTheClosingMessage(t *testing.T) {
	if got := finalAnswer([]byte(`{"last_assistant_message":"Done."}`), "Let me look.\nDone."); got != "Done." {
		t.Errorf("got %q", got)
	}
	if got := finalAnswer([]byte(`{}`), "Done."); got != "Done." {
		t.Errorf("got %q", got)
	}
}
