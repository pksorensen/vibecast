package hooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pksorensen/vibecast/internal/types"
)

var testStream = &types.SessionFile{SessionID: "s-updates"}

type sentUpdate struct {
	Kind    string `json:"sessionUpdate"`
	Message string `json:"messageId"`
	Tool    string `json:"toolCallId"`
	Title   string `json:"title"`
	Status  string `json:"status"`
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
	Meta map[string]string `json:"_meta"`
}

func sentUpdates(t *testing.T, p map[string]interface{}, agentID string) []sentUpdate {
	t.Helper()
	noteTakesUpdates(testStream.SessionID, []byte(`{"ok":true,"takesUpdates":true}`))
	var out struct {
		Updates []sentUpdate `json:"updates"`
	}
	if err := json.Unmarshal(withUpdates(testStream, p, agentID), &out); err != nil {
		t.Fatal(err)
	}
	for _, u := range out.Updates {
		if _, err := time.Parse(time.RFC3339, u.Meta["dk.agentics/at"]); err != nil {
			t.Errorf("%s has no time: %v", u.Kind, u.Meta)
		}
	}
	return out.Updates
}

func rowsOf(t *testing.T, stream string, lines ...string) []map[string]interface{} {
	t.Helper()
	t.Setenv("VIBECAST_HOME", t.TempDir())
	file := filepath.Join(t.TempDir(), "transcript.jsonl")
	var all string
	for _, l := range lines {
		all += l + "\n"
	}
	if err := os.WriteFile(file, []byte(all), 0o600); err != nil {
		t.Fatal(err)
	}
	return readTranscriptIncrement(stream, file)
}

func TestUpdatesFromClaude(t *testing.T) {
	rows := rowsOf(t, "s-claude",
		`{"type":"assistant","uuid":"a1","timestamp":"2026-12-31T10:00:00Z","message":{"model":"m","content":[{"type":"text","text":"I look first."}]}}`,
		`{"type":"assistant","uuid":"a2","timestamp":"2026-12-31T10:00:01Z","message":{"model":"m","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"false"}}]}}`,
		`{"type":"user","uuid":"u1","timestamp":"2026-12-31T10:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"no"}]}}`,
		`{"type":"assistant","uuid":"side","isSidechain":true,"timestamp":"2026-12-31T10:00:03Z","message":{"model":"m","content":[{"type":"text","text":"a subagent"}]}}`)
	got := sentUpdates(t, map[string]interface{}{
		"subtype": "tool_use", "toolName": "Read", "toolUseId": "t2", "toolInput": map[string]interface{}{"file_path": "/w/a.go"}, "transcriptLines": rows,
	}, "")
	if len(got) != 4 {
		t.Fatalf("want text, start, failure and the hook's own tool, got %+v", got)
	}
	if got[0].Kind != "agent_message" || got[0].Message != "a1" || got[0].Content[0].Text != "I look first." || got[0].Meta["dk.agentics/at"][:19] != "2026-12-31T10:00:00" {
		t.Errorf("text: %+v", got[0])
	}
	if got[1].Tool != "t1" || got[1].Title != "Bash: false" || got[1].Status != "in_progress" {
		t.Errorf("start: %+v", got[1])
	}
	if got[2].Tool != "t1" || got[2].Status != "failed" {
		t.Errorf("failure: %+v", got[2])
	}
	if got[3].Tool != "t2" || got[3].Title != "Read: /w/a.go" || got[3].Status != "in_progress" {
		t.Errorf("hook: %+v", got[3])
	}
}

func TestUpdatesToolEndAndSubagent(t *testing.T) {
	t.Setenv("VIBECAST_HOME", t.TempDir())
	end := func() map[string]interface{} {
		return map[string]interface{}{"subtype": "tool_use_end", "toolName": "Bash", "toolUseId": "t1", "toolInput": map[string]interface{}{"command": "ls"}}
	}
	if got := sentUpdates(t, end(), ""); len(got) != 1 || got[0].Tool != "t1" || got[0].Status != "completed" {
		t.Errorf("end: %+v", got)
	}
	if got := sentUpdates(t, end(), "agent-1"); len(got) != 0 {
		t.Errorf("a subagent's tool is not the conversation's: %+v", got)
	}
	if got := sentUpdates(t, map[string]interface{}{"subtype": "assistant_response", "text": "x"}, ""); got != nil {
		t.Errorf("nothing to tell: %+v", got)
	}
}

// Codex rows have no id. The place in the file is one, and two rows never share it.
func TestUpdatesFromCodex(t *testing.T) {
	rows := rowsOf(t, "s-codex", codexUserMsg, codexAssistantMsg, codexAssistantMsg, codexTaskComplete)
	got := sentUpdates(t, map[string]interface{}{"subtype": "assistant_response", "transcriptLines": rows}, "")
	if len(got) != 2 || got[0].Message == "" || got[0].Message == got[1].Message || got[0].Content[0].Text != "CONFORMcodex01" {
		t.Fatalf("got %+v", got)
	}
}

// An older server would show the field to its viewers without hiding the secrets in it.
func TestUpdatesOnlyToAServerThatTakesThem(t *testing.T) {
	t.Setenv("VIBECAST_HOME", t.TempDir())
	sent := func() bool {
		return strings.Contains(string(withUpdates(testStream, map[string]interface{}{"subtype": "tool_use", "toolName": "Bash", "toolUseId": "t1"}, "")), `"updates"`)
	}
	for _, answer := range []string{"", `{"ok":true}`, `{"takesUpdates":false}`, "<html>"} {
		if noteTakesUpdates(testStream.SessionID, []byte(answer)); sent() {
			t.Errorf("sent after the answer %q", answer)
		}
	}
	noteTakesUpdates("another", []byte(`{"takesUpdates":true}`))
	if sent() {
		t.Error("sent on another session's answer")
	}
	if noteTakesUpdates(testStream.SessionID, []byte(`{"takesUpdates":true}`)); !sent() {
		t.Error("not sent to a server that takes them")
	}
}

// The server hides secrets by their pattern. A secret cut in two has no pattern.
func TestUpdatesDoNotCutATitle(t *testing.T) {
	t.Setenv("VIBECAST_HOME", t.TempDir())
	command := "echo " + strings.Repeat("x", 100) + " Bearer " + strings.Repeat("a", 60)
	got := sentUpdates(t, map[string]interface{}{"subtype": "tool_use", "toolName": "Bash", "toolUseId": "t1", "toolInput": map[string]interface{}{"command": command}}, "")
	if len(got) != 1 || got[0].Title != "Bash: "+command {
		t.Errorf("got %+v", got)
	}
}
