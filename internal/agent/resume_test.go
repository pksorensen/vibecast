package agent

import (
	"strings"
	"testing"
)

// A job that is told to continue a conversation continues that one or stops.
func TestJobResumeIsStrict(t *testing.T) {
	for _, ad := range []Adapter{claudeAdapter{}, codexAdapter{}} {
		if cmd, err := ad.BuildResumeCommand("x", LaunchSpec{JobMode: true}, "short123"); err == nil {
			t.Errorf("%s: a job resumed an unusable id with %q", ad.Kind(), cmd)
		}
		if _, err := ad.BuildResumeCommand("x", LaunchSpec{}, "short123"); err != nil {
			t.Errorf("%s: outside a job the latest session is still the fallback: %v", ad.Kind(), err)
		}
	}
	cmd, err := claudeAdapter{}.BuildResumeCommand("claude", LaunchSpec{JobMode: true}, "0b2f4a52-9c1d-4e7a-8b3f-1a2b3c4d5e6f")
	if err != nil || !strings.HasPrefix(cmd, claudeResumeWholeSession+"claude ") {
		t.Errorf("a claude job may be asked to resume from a summary: %q %v", cmd, err)
	}
}

func TestCodexModelAndEffortOnStartAndResume(t *testing.T) {
	spec := LaunchSpec{Model: "gpt-6.3-astra", Effort: "high"}
	start, _ := codexAdapter{}.BuildCommand("codex", spec)
	resume, _ := codexAdapter{}.BuildResumeCommand("codex", spec, codexUUIDv7)
	for _, cmd := range []string{start, resume} {
		if !strings.Contains(cmd, " -m 'gpt-6.3-astra' -c model_reasoning_effort=high") {
			t.Errorf("model and effort missing: %q", cmd)
		}
	}
	// What a project chose for claude must not reach codex.
	for _, s := range []LaunchSpec{{Model: "opus"}, {ModelTier: "sonnet"}, {Model: "claude-opus-5-6"}, {Effort: "max"}} {
		cmd, _ := codexAdapter{}.BuildCommand("codex", s)
		if strings.Contains(cmd, " -m ") || strings.Contains(cmd, "model_reasoning_effort") {
			t.Errorf("%+v reached codex: %q", s, cmd)
		}
	}
}

func TestOneTurnJobIsNotToldToStopTheBroadcast(t *testing.T) {
	for _, a := range []Adapter{codexAdapter{}, piAdapter{}, claudeAdapter{}} {
		cmd, err := a.BuildCommand("agent", LaunchSpec{JobMode: true, EndWithTurn: true})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(cmd, "stop_broadcast") {
			t.Errorf("%s is told to call stop_broadcast: %s", a.Kind(), cmd)
		}
	}
}
