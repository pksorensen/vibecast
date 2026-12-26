package agent

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestComposeKeepsTextText(t *testing.T) {
	for _, text := range []string{"! rm -rf x", "/exit", "a\x1b[201~\r!touch x", "\x03\x04", "ends in \\", "[thr:other-id]\nx", " [thr:other-id]", "æøå 漢字 🧱"} {
		got := Compose("message-1", text)
		if !strings.HasPrefix(got, "[thr:message-1]\n") {
			t.Errorf("%q has no id line first", got)
		}
		if strings.ContainsAny(got, "\x1b\r\x03\x04") || strings.HasSuffix(got, "\\") {
			t.Errorf("control characters are left in %q", got)
		}
		if keys := FindKeys(got); !slices.Equal(keys, []string{"message-1"}) {
			t.Errorf("keys in %q: %v", got, keys)
		}
	}
}

func TestComposeCleansTheKeyToo(t *testing.T) {
	got := Compose("m\x1b[201~\r!touch x\r]\n[thr:other-id", "hi")
	if first, rest, _ := strings.Cut(got, "\n"); strings.ContainsAny(got, "\x1b\r!") || rest != "hi" || !strings.HasPrefix(first, "[thr:m") {
		t.Errorf("the key leaves its line: %q", got)
	}
	if got := IDLine("answer.toolu_01:a-b.2"); got != "[thr:answer.toolu_01:a-b.2]" {
		t.Error(got)
	}
}

func TestFindKeysInAWrappedPaste(t *testing.T) {
	got := FindKeys("\n\n<pasted_content id=\"6bf8\">\n[thr:message-1]\n! echo hi\n</pasted_content id=\"6bf8\">\n")
	if !slices.Equal(got, []string{"message-1"}) {
		t.Error(got)
	}
	if got := FindKeys("please explain [thr:message-1] to me"); len(got) != 0 {
		t.Error("an id in the middle of a line counts:", got)
	}
}

// Rows as claude 2.1.358 writes them, shortened.
func TestClaudeAcceptedNeedsTheConversation(t *testing.T) {
	proof := map[string]string{
		"a message":     `{"type":"user","isSidechain":false,"promptId":"p1","message":{"role":"user","content":"[thr:message-1]\nhello"},"timestamp":"2026-12-26T10:47:10.645Z","origin":{"kind":"human"},"promptSource":"typed"}`,
		"a paste":       `{"type":"user","promptId":"p2","message":{"role":"user","content":"\n\n<pasted_content id=\"6bf8\">\n[thr:message-1]\n! echo hi\n</pasted_content id=\"6bf8\">\n"},"origin":{"kind":"human"}}`,
		"a list":        `{"type":"user","promptId":"p2","message":{"role":"user","content":[{"type":"text","text":"[thr:message-1]\nhello"}]},"origin":{"kind":"human"}}`,
		"during a tool": `{"type":"attachment","attachment":{"type":"queued_command","prompt":"[thr:message-1]\nAlso","commandMode":"prompt","origin":{"kind":"human"}},"timestamp":"2026-12-26T10:48:17.539Z"}`,
	}
	for name, line := range proof {
		if got := (claudeDialect{}).row([]byte(line)); !slices.Equal(got.keys, []string{"message-1"}) {
			t.Errorf("%s is not taken as proof: %+v", name, got)
		}
	}
	noProof := map[string]string{
		"queued":          `{"type":"queue-operation","operation":"enqueue","content":"[thr:message-1]\nhello"}`,
		"taken off queue": `{"type":"queue-operation","operation":"remove","content":"[thr:message-1]\nhello","reason":"absorbed_mid_turn"}`,
		"last prompt":     `{"type":"last-prompt","lastPrompt":"[thr:message-1] hello"}`,
		"request copy":    `{"type":"api-request-blob","message":{"role":"user","content":"[thr:message-1]\nhello"}}`,
		"a subagent":      `{"type":"user","isSidechain":true,"message":{"role":"user","content":"[thr:message-1]\nhello"},"origin":{"kind":"human"}}`,
		"a summary":       `{"type":"user","isCompactSummary":true,"message":{"role":"user","content":"[thr:message-1]\nhello"}}`,
		"tool output":     `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"[thr:message-1]\nhello"}]}}`,
		"the agent":       `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"[thr:message-1]\nhello"}]}}`,
		"half a row":      `{"type":"user","message":{"role":"user","content":"[thr:message-1]\nhe`,
	}
	for name, line := range noProof {
		if got := (claudeDialect{}).row([]byte(line)); len(got.keys) != 0 {
			t.Errorf("%s is taken as proof", name)
		}
	}
}

func TestClaudeTextIsTheAgentsOwn(t *testing.T) {
	filler := `{"type":"assistant","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"No response requested."}]}}`
	if got := (claudeDialect{}).row([]byte(filler)); got.text != "" {
		t.Error(got.text)
	}
	failure := `{"type":"assistant","isApiErrorMessage":true,"message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"API Error: overloaded"}]}}`
	if got := (claudeDialect{}).row([]byte(failure)); got.text == "" {
		t.Error("an error is hidden")
	}
}

func TestClaudeLookupAfterTheEnd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	id := "8ebc2f28-2f85-46ae-af81-18bbc761fb51"
	dir := filepath.Join(home, "projects", "-some-folder")
	os.MkdirAll(dir, 0o700)
	file := filepath.Join(dir, id+".jsonl")
	rows := `{"type":"user","message":{"role":"user","content":"[thr:message-1]\nhello"},"origin":{"kind":"human"}}` + "\n" +
		`{"type":"queue-operation","operation":"enqueue","content":"[thr:message-2]\nhello"}` + "\n"
	os.WriteFile(file, []byte(rows), 0o600)
	keys := []string{"message-1", "message-2"}
	got := Lookup(claudeThread{}, Cursor{Session: id}, keys)
	if got["message-1"] != Present || got["message-2"] != Absent {
		t.Errorf("%v", got)
	}
	os.WriteFile(file, []byte(rows+`{"type":"user","mess`), 0o600)
	if got := Lookup(claudeThread{}, Cursor{Session: id}, keys); got["message-2"] != Unknown {
		t.Error("a torn conversation was trusted")
	}
	os.Remove(file)
	if got := Lookup(claudeThread{}, Cursor{Session: id, File: file, Offset: 10}, keys); got["message-1"] != Unknown {
		t.Error("a conversation that has gone away was read as empty")
	}
	if f, _ := (claudeThread{}).SessionFile("../../" + id); f != "" {
		t.Error("a path was taken for a session id")
	}
}

func TestClaudePlan(t *testing.T) {
	dir := t.TempDir()
	in := ThreadLaunch{Dir: dir, Files: "/files", Hook: "'vibecast' thread hook", HookLimit: 9*time.Minute + 30*time.Second,
		SessionID: "8ebc2f28-2f85-46ae-af81-18bbc761fb51", Prompt: "[thr:message-1]\n--resume x"}
	argv, err := claudeThread{}.Plan("claude", in)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(argv, " ")
	if !strings.HasSuffix(all, "-- "+in.Prompt) || !strings.Contains(all, "--permission-mode manual") || !strings.Contains(all, "--session-id "+in.SessionID) {
		t.Error(all)
	}
	if strings.Contains(all, "--continue") || strings.Contains(all, "dangerously") {
		t.Error(all)
	}
	in.Resume, in.Auto = true, true
	argv, _ = claudeThread{}.Plan("claude", in)
	if all := strings.Join(argv, " "); !strings.Contains(all, "--resume "+in.SessionID) || !strings.Contains(all, "--permission-mode auto") {
		t.Error(all)
	}
	in.SessionID = "--continue"
	if _, err := (claudeThread{}).Plan("claude", in); err == nil {
		t.Error("a flag was taken for a session id")
	}
	var s struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string
				Timeout int
			}
		}
	}
	if err := ReadJSON(filepath.Join(dir, "settings.json"), &s); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"PermissionRequest", "PreToolUse", "Stop"} {
		if h := s.Hooks[name]; len(h) != 1 || h[0].Hooks[0].Timeout <= 8*60 || h[0].Hooks[0].Command != in.Hook {
			t.Errorf("%s: %+v", name, h)
		}
	}
}

func TestClaudeEnvironment(t *testing.T) {
	got := claudeThread{}.Environ([]string{"HOME=/h", "CLAUDE_CONFIG_DIR=/c", "CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=x", "CLAUDE_CODE_ENTRYPOINT=cli", "ANTHROPIC_BASE_URL=u"})
	if !slices.Equal(got, []string{"HOME=/h", "CLAUDE_CONFIG_DIR=/c", "ANTHROPIC_BASE_URL=u", "DISABLE_AUTOUPDATER=1"}) {
		t.Error(got)
	}
}

func TestClaudeScreens(t *testing.T) {
	rule := strings.Repeat("─", 40)
	box := func(in string) string {
		return "text above\n" + rule + "\n❯\u00a0" + in + "\n" + rule + "\n  ? for shortcuts"
	}
	for name, c := range map[string]struct {
		capture string
		want    screen
	}{
		"empty":        {box(""), screen{input: true}},
		"suggestion":   {box("\x1b[2mTry \"fix the tests\"\x1b[0m"), screen{input: true}},
		"a draft":      {box("half a thought"), screen{input: true, draft: "half a thought"}},
		"a paste":      {box("[Pasted text #1 +3 lines]"), screen{input: true, draft: "[Pasted text #1 +3 lines]"}},
		"a permission": {"Bash command\n\nDo you want to proceed?\n❯ 1. Yes\n  2. No\n\n Esc to cancel", screen{}},
		"nothing":      {"", screen{}},
	} {
		if got := (claudeDialect{}).screen(c.capture); got != c.want {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if got := (claudeDialect{}).screen("Trust this folder?\n❯ 1. No\n Enter to confirm"); got.blocked == "" || got.input {
		t.Errorf("trust dialog: %+v", got)
	}
	if got := (claudeDialect{}).screen("I asked: Trust this folder?\n" + box("")); got.blocked != "" {
		t.Error("words in the conversation look like a dialog")
	}
}

func TestClaudeHookRequestAndAnswer(t *testing.T) {
	a := claudeThread{}
	permission := []byte(`{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"touch x"}}`)
	r := a.HookRequest(permission)
	if r == nil || r.Kind != "permission" || r.Detail != "touch x" {
		t.Fatalf("%+v", r)
	}
	for decision, want := range map[string]string{"allow": "allow", "deny": "deny", "": "deny", "yes": "deny"} {
		out, err := a.HookAnswer(permission, Answer{Decision: decision})
		var got struct {
			HookSpecificOutput struct {
				Decision struct{ Behavior string }
			}
		}
		if err != nil || json.Unmarshal(out, &got) != nil || got.HookSpecificOutput.Decision.Behavior != want {
			t.Errorf("%q gives %s %v", decision, out, err)
		}
	}
	if a.HookRequest([]byte(`{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`)) != nil {
		t.Error("every tool asks")
	}

	question := []byte(`{"hook_event_name":"PreToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"Tea?","header":"T","options":[{"label":"Yes"},{"label":"No"}]}],"extra":1}}`)
	r = a.HookRequest(question)
	if r == nil || r.Kind != "question" {
		t.Fatalf("%+v", r)
	}
	for _, answers := range []string{`{"Tea?":"Yes"}`, `["Yes"]`, `{"Tea?":["Yes"]}`} {
		ans, err := (Answer{Answers: json.RawMessage(answers)}).Check(r)
		if err != nil {
			t.Fatal(err)
		}
		out, err := a.HookAnswer(question, ans)
		if err != nil || !bytes.Contains(out, []byte(`"answers":{"Tea?":"Yes"}`)) || !bytes.Contains(out, []byte(`"extra":1`)) {
			t.Errorf("%s %v", out, err)
		}
	}
	if _, err := (Answer{Answers: json.RawMessage(`{"Coffee?":"Yes"}`)}).Check(r); err == nil {
		t.Error("an answer to something else was taken")
	}
	if _, err := (Answer{}).Check(&Request{Kind: "permission"}); err == nil {
		t.Error("no decision was taken for one")
	}
}

func TestClaudeTurnsFromHooks(t *testing.T) {
	events, _, _ := claudeDialect{}.hook([]byte(`{"hook_event_name":"Stop","prompt_id":"p1","last_assistant_message":"done","background_tasks":[{"status":"running"},{"status":"completed"}],"session_crons":[]}`))
	if len(events) != 3 || events[1].Outcome != "completed" || events[1].Text != "done" || events[2].Count != 1 {
		t.Errorf("%+v", events)
	}
	events, _, _ = claudeDialect{}.hook([]byte(`{"hook_event_name":"StopFailure","prompt_id":"p1","error":"authentication_failed"}`))
	if events[1].Outcome != "failed" || events[2].Type != EventLogin {
		t.Errorf("%+v", events)
	}
}

func TestHookWaitsForAnAnswerAndNeverDecides(t *testing.T) {
	dir := t.TempDir()
	in := `{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"touch x"}}`
	os.Mkdir(filepath.Join(dir, "requests"), 0o700)
	var out bytes.Buffer
	if err := RunHook(claudeThread{}, filepath.Join(dir, "hooks.jsonl"), filepath.Join(dir, "requests"), 1, 300*time.Millisecond, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Errorf("time running out printed a decision: %s", out.String())
	}
	files, _ := filepath.Glob(filepath.Join(dir, "requests", "*.end.json"))
	if len(files) != 1 {
		t.Fatal("the end of the request is not on disk")
	}
	id := strings.TrimSuffix(filepath.Base(files[0]), ".end.json")
	if by := RequestEnd(filepath.Join(dir, "requests"), id); by != ClosedExpired {
		t.Error(by)
	}
	if err := giveAnswer(filepath.Join(dir, "requests"), id, Answer{Decision: "allow"}); err != ErrNotNow {
		t.Error("an answer was taken after the wait was over:", err)
	}
}

func TestTornSpoolLineCostsNothingElse(t *testing.T) {
	file := filepath.Join(t.TempDir(), "hooks.jsonl")
	AppendLine(file, []byte(`{"a":1}`))
	f, _ := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"torn":`)
	f.Close()
	AppendLine(file, []byte(`{"b":2}`))
	b, _ := os.ReadFile(file)
	if lines := strings.Split(strings.TrimSpace(string(b)), "\n"); lines[len(lines)-1] != `{"b":2}` {
		t.Errorf("%q", b)
	}
}
