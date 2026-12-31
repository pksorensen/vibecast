package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// told writes the events of a conversation in short.
func told(events []Event) (out []string) {
	for _, e := range events {
		line := string(e.Type)
		switch e.Type {
		case EventMessage, EventText:
			line += fmt.Sprintf(" id=%s key=%s %q", e.ID, e.Key, e.Text)
		case EventToolStarted:
			line += " " + e.Tool.ID + " " + e.Tool.Class + " " + e.Tool.Summary
		case EventToolEnded:
			line += fmt.Sprintf(" %s %t", e.Tool.ID, e.Tool.OK)
		default:
			continue // turns are not part of the history
		}
		if e.Old {
			line += " old"
		}
		out = append(out, line)
	}
	return out
}

func compare(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// claudeRows has the form of the program's own files, with invented text.
const claudeRows = `{"type":"user","uuid":"u1","promptId":"p1","timestamp":"2026-12-26T10:00:00Z","origin":{"kind":"human"},"message":{"role":"user","content":"[thr:message-1]\nlist the files"}}
{"type":"assistant","uuid":"a1","timestamp":"2026-12-26T10:00:01Z","message":{"model":"m","role":"assistant","content":[{"type":"thinking","thinking":"hidden"}]}}
{"type":"assistant","uuid":"a2","timestamp":"2026-12-26T10:00:02Z","message":{"model":"m","role":"assistant","content":[{"type":"text","text":"I will look."}]}}
{"type":"assistant","uuid":"a3","timestamp":"2026-12-26T10:00:03Z","message":{"model":"m","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}},{"type":"tool_use","id":"toolu_2","name":"Read","input":{"file_path":"/x"}}]}}
{"type":"user","uuid":"u2","promptId":"p1","timestamp":"2026-12-26T10:00:04Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"a b"},{"type":"tool_result","tool_use_id":"toolu_2","is_error":true,"content":"no"}]}}
{"type":"queue-operation","operation":"enqueue","timestamp":"2026-12-26T10:00:05Z","content":"[thr:message-2]\nand then"}
{"type":"attachment","uuid":"q1","timestamp":"2026-12-26T10:00:05Z","attachment":{"type":"queued_command","commandMode":"prompt","prompt":"[thr:message-2]\nand then"}}
{"type":"attachment","uuid":"q2","timestamp":"2026-12-26T10:00:05Z","attachment":{"type":"queued_command","commandMode":"task-notification","prompt":"a program says"}}
{"type":"user","isSidechain":true,"uuid":"s1","timestamp":"2026-12-26T10:00:06Z","origin":{"kind":"human"},"message":{"role":"user","content":"a subagent"}}
{"type":"user","isMeta":true,"uuid":"m1","timestamp":"2026-12-26T10:00:06Z","message":{"role":"user","content":"a hook"}}
{"type":"user","uuid":"c1","timestamp":"2026-12-26T10:00:07Z","origin":{"kind":"human"},"message":{"role":"user","content":"<command-name>/status</command-name>"}}
{"type":"user","uuid":"i1","timestamp":"2026-12-26T10:00:08Z","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}
{"type":"user","uuid":"n1","timestamp":"2026-12-26T10:00:08Z","message":{"role":"user","content":"nobody knows from whom"}}
{"type":"assistant","uuid":"y1","timestamp":"2026-12-26T10:00:09Z","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"No response requested."}]}}
{"type":"user","uuid":"u3","promptId":"p2","timestamp":"2026-12-26T10:00:10Z","origin":{"kind":"human"},"message":{"role":"user","content":"\n\n<pasted_content id=\"6bf8\">\ntyped before\n[thr:message-3]\ntwo\nlines\n[thr:message-4]\nfour\n</pasted_content id=\"6bf8\">\n"}}
{"type":"assistant","uuid":"a4","timestamp":"2026-12-26T10:00:11Z","message":{"model":"m","role":"assistant","content":[{"type":"text","text":"Done."}]}}
{"type":"assistant","uuid":"a5","timest`

var claudeStory = []string{
	`message id=u1 key=message-1 "list the files"`,
	`text id=a2 key= "I will look."`,
	`tool.started toolu_1 shell ls`,
	`tool.started toolu_2 read /x`,
	`tool.ended toolu_1 true`,
	`tool.ended toolu_2 false`,
	`message id=q1 key=message-2 "and then"`,
	`message id=u3 key= "typed before"`,
	`message id=u3 key=message-3 "two\nlines"`,
	`message id=u3 key=message-4 "four"`,
	`text id=a4 key= "Done."`,
}

func TestClaudeHistory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "s.jsonl")
	os.WriteFile(file, []byte(claudeRows), 0o600)
	events, end, err := History(claudeThread{}, file, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	compare(t, told(events), claudeStory)
	if want := int64(strings.LastIndex(claudeRows, "\n") + 1); end != want { // the torn row comes later
		t.Errorf("read to %d, want %d", end, want)
	}

	// Up to an offset and from there on is the same as all of it.
	half := int64(strings.Index(claudeRows, `{"type":"queue-operation"`))
	first, _, _ := History(claudeThread{}, file, 0, half)
	rest, _, _ := History(claudeThread{}, file, half, -1)
	compare(t, append(told(first), told(rest)...), claudeStory)

	// And so is reading it live, except for tools, which the hooks tell of too.
	dir := t.TempDir()
	at := time.Date(2026, 12, 26, 9, 59, 0, 0, time.UTC)
	hook := func(at time.Time, session string) {
		AppendLine(filepath.Join(dir, "hooks.jsonl"), []byte(fmt.Sprintf(`{"at":%q,"raw":{"hook_event_name":"SessionStart","session_id":%q,"transcript_path":%q}}`, at.Format(time.RFC3339Nano), session, file)))
	}
	hook(at, "s")
	read := func(rt Runtime, c Cursor) (all []Event) {
		rt.Spool = filepath.Join(dir, "hooks.jsonl")
		s := claudeThread{}.Attach(rt)
		for i := 0; i < 5; i++ {
			events, next, err := s.Events(c)
			if err != nil {
				t.Fatal(err)
			}
			all, c = append(all, events...), next
		}
		return all
	}
	compare(t, told(read(Runtime{Whole: true}, Cursor{Session: "s"})), claudeStory)

	// A terminal that came to the conversation later marks what was there before.
	os.Remove(filepath.Join(dir, "hooks.jsonl"))
	hook(time.Date(2026, 12, 26, 10, 0, 9, 0, time.UTC), "s")
	var want []string
	for i, line := range claudeStory {
		if i < 7 {
			line += " old"
		}
		want = append(want, line)
	}
	compare(t, told(read(Runtime{Whole: true}, Cursor{Session: "another"})), want)

	// Without Whole, as a thread reads it, nothing of this is new.
	compare(t, told(read(Runtime{}, Cursor{Session: "s"})), []string{`text id=a2 key= "I will look."`, `text id=a4 key= "Done."`})
}

func TestFakeHistory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "s.talk")
	os.WriteFile(file, []byte(`{"at":"2026-12-26T10:00:00Z","id":"r1","who":"person","turn":"t1","text":"[thr:message-1]\nhi"}
{"at":"2026-12-26T10:00:01Z","id":"r2","who":"tool","call":"c1","tool":"shell","text":"ls"}
{"at":"2026-12-26T10:00:02Z","id":"r3","who":"tool-done","call":"c1","ok":true}
{"at":"2026-12-26T10:00:02Z","id":"r4","who":"queue","text":"later"}
{"at":"2026-12-26T10:00:03Z","id":"r5","who":"agent","text":"hello"}
`), 0o600)
	events, _, err := History(fakeThread{}, file, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	compare(t, told(events), []string{`message id=r1 key=message-1 "hi"`, `tool.started c1 shell ls`, `tool.ended c1 true`, `text id=r5 key= "hello"`})
}

func TestClaudeRequestsNameTheirToolAndSubagent(t *testing.T) {
	r := claudeThread{}.HookRequest([]byte(`{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_use_id":"toolu_1","agent_id":"helper","tool_input":{"command":"ls"}}`))
	if r == nil || r.ToolID != "toolu_1" || r.Agent != "helper" {
		t.Errorf("got %+v", r)
	}
	edit := claudeThread{}.HookRequest([]byte(`{"hook_event_name":"PermissionRequest","tool_name":"Edit","tool_input":{"file_path":"/a","old_string":"x","new_string":"y"}}`))
	if edit == nil || edit.Detail != "/a" || !strings.Contains(string(edit.Input), `"new_string":"y"`) {
		t.Errorf("got %+v", edit)
	}
	ask := []byte(`{"hook_event_name":"PreToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"Tea?","options":[{"label":"Yes"}]}]}}`)
	out, err := claudeThread{}.HookAnswer(ask, Answer{Decision: AskInText, Reason: "Ask in your reply."})
	if err != nil || !strings.Contains(string(out), `"permissionDecisionReason":"Ask in your reply."`) || !strings.Contains(string(out), `"deny"`) {
		t.Errorf("%s %v", out, err)
	}
}
