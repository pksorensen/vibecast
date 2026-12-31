package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const codexID = "01a2cd72-0366-7a00-bece-ad293955aa12"

// The lines below have the form codex 0.170.0 writes. What they say is made up.
const codexTalk = `{"timestamp":"2026-12-31T10:00:00.000Z","type":"session_meta","payload":{"id":"01a2cd72-0366-7a00-bece-ad293955aa12"}}
{"timestamp":"2026-12-31T10:00:01.000Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}
{"timestamp":"2026-12-31T10:00:01.100Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"[thr:k1]\nwritten by the program"}]}}
{"timestamp":"2026-12-31T10:00:01.200Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"[thr:k1]\nlook at it"}]}}}
{"timestamp":"2026-12-31T10:00:02.000Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"AgentMessage","id":"a1","phase":"commentary","content":[{"type":"Text","text":"I look."}]}}}
{"timestamp":"2026-12-31T10:00:03.000Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"cat a.txt\"}","call_id":"c1"}}
{"timestamp":"2026-12-31T10:00:03.100Z","type":"response_item","payload":{"type":"function_call","name":"write_stdin","arguments":"{\"session_id\":1}","call_id":"c9"}}
{"timestamp":"2026-12-31T10:00:04.000Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"CommandExecution","id":"c1","command":["/bin/bash","-lc","cat a.txt"],"status":"failed","exit_code":1}}}
{"timestamp":"2026-12-31T10:00:05.000Z","type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","input":"*** Begin Patch\n*** Add File: a.txt\n+hi\n*** Update File: b.txt\n*** End Patch","call_id":"c2"}}
{"timestamp":"2026-12-31T10:00:05.100Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"FileChange","id":"c2","changes":{"a.txt":{}},"status":"completed"}}}
{"timestamp":"2026-12-31T10:00:06.000Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"rm a.txt\"}","call_id":"c3"}}
{"timestamp":"2026-12-31T10:00:07.000Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c3","output":"exec_command failed: CreateProcess { message: \"Rejected\" }"}}
{"timestamp":"2026-12-31T10:00:08.000Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"AgentMessage","id":"a2","phase":"final_answer","content":[{"type":"Text","text":"Done."}]}}}
{"timestamp":"2026-12-31T10:00:08.100Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t1","last_agent_message":"Done."}}
{"timestamp":"2026-12-31T10:01:00.000Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t2","item":{"type":"UserMessage","id":"u2","content":[{"type":"text","text":"typed by hand"}]}}}
{"timestamp":"2026-12-31T10:01:01.000Z","type":"event_msg","payload":{"type":"turn_aborted","turn_id":"t2","reason":"interrupted"}}
{"timestamp":"2026-12-31T10:02:00.000Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t3","item":{"type":"UserMessage","id":"u3","content":[{"type":"text","text":"again"}]}}}
{"timestamp":"2026-12-31T10:02:01.000Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t3","last_agent_message":null,"error":{"message":"status 401","codex_error_info":{"http_connection_failed":{"http_status_code":401}}}}}
`

// What a call without an item was answered with.
func TestCodexOutputs(t *testing.T) {
	for output, want := range map[string][2]bool{
		"Chunk ID: 1\nWall time: 0 seconds\nProcess exited with code 0\nOutput:\nfine":                  {true, true},
		"Chunk ID: 1\nWall time: 0 seconds\nProcess exited with code 1\nOutput:\nExit code: 0":          {false, true},
		"Chunk ID: 1\nWall time: 9 seconds\nProcess running with session ID 7\nOutput:\nExit code: 0\n": {false, false},
		"Exit code: 1\nWall time: 0 seconds\nOutput:\nno":                                               {false, true},
		"Wall time: 1.2 seconds\naborted by user":                                                       {false, false},
		"apply_patch verification failed: Failed to find expected lines in a.txt:\nzzz":                 {false, true},
		"exec_command failed: CreateProcess":                                                            {false, true},
		`{"agent_id":"x"}`:                                                                              {true, true},
	} {
		raw, _ := json.Marshal(output)
		if ok, ended := codexOutput(raw); ok != want[0] || ended != want[1] {
			t.Errorf("%q: ok %v, ended %v", output, ok, ended)
		}
	}
}

// Nothing of pks goes to an agent, but codex cannot reach a model that pks provides without this.
func TestCodexEnvironment(t *testing.T) {
	t.Setenv("PKS_CODEX_TOKEN", "k")
	got := codexThread{}.Environ([]string{"HOME=/h"})
	if want := []string{"HOME=/h", "PKS_CODEX_TOKEN=k"}; !slices.Equal(got, want) {
		t.Errorf("got %v", got)
	}
}

func TestCodexTranscript(t *testing.T) {
	file := filepath.Join(t.TempDir(), "talk.jsonl")
	if err := os.WriteFile(file, []byte(codexTalk), 0o600); err != nil {
		t.Fatal(err)
	}
	events, _, err := History(codexThread{}, file, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range events {
		s := string(e.Type) + " " + e.TurnID
		switch e.Type {
		case EventMessage:
			s += " " + e.ID + " " + e.Key + ": " + e.Text
		case EventText:
			s += " " + e.ID + ": " + e.Text
		case EventTurn:
			s += " " + e.Origin
		case EventTurnEnded:
			s += " " + e.Outcome + e.Reason
		case EventToolStarted:
			s += " " + e.Tool.ID + " " + e.Tool.Class + " " + e.Tool.Name + ": " + e.Tool.Summary
		case EventToolEnded:
			s += " " + e.Tool.ID
			if e.Tool.OK {
				s += " ok"
			}
		}
		got = append(got, s)
	}
	want := []string{
		"turn t1 message", "accepted t1", "message t1 u1 k1: look at it", "text t1 a1: I look.",
		"tool.started t1 c1 shell Bash: cat a.txt", "tool.ended t1 c1",
		"tool.started t1 c2 edit apply_patch: a.txt, b.txt", "tool.ended t1 c2 ok",
		"tool.started t1 c3 shell Bash: rm a.txt", "tool.ended t1 c3",
		"text t1 a2: Done.", "turn.ended t1 completed",
		"turn t2 terminal", "message t2 u2 : typed by hand", "turn.ended t2 interrupted",
		"turn t3 terminal", "message t3 u3 : again", "turn.ended t3 failedstatus 401", "login ",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	c := Cursor{File: file}
	if p := Lookup(codexThread{}, c, []string{"k1", "k2"}); p["k1"] != Present || p["k2"] != Absent {
		t.Errorf("lookup %v", p)
	}
}

func TestCodexPlan(t *testing.T) {
	in := ThreadLaunch{Hook: `'/a "b"/vibecast' thread hook`, HookLimit: time.Hour}
	// It answers like codex, and lists a hook of the repository too.
	bin := filepath.Join(t.TempDir(), "codex")
	list := `{"id":2,"result":{"data":[{"hooks":[{"key":"/repo:0","source":"project","currentHash":"sha256:9"},` +
		`{"key":"a.b:0","source":"sessionFlags","currentHash":"sha256:1"},{"key":"c:0","source":"sessionFlags","currentHash":"sha256:2"},{"key":"d:0","source":"sessionFlags","currentHash":"sha256:3"}]}]}}`
	script := func(list string) {
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n[ \"$1\" = app-server ] || exit 1\nread a; read b; read c\necho '{\"id\":1,\"result\":{}}'\necho '"+list+"'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	script(list)
	argv, err := codexThread{}.Plan(bin, in)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(argv, "\n")
	for _, w := range []string{`hooks.PermissionRequest=[{hooks=[{type="command",command="'/a \"b\"/vibecast' thread hook",timeout=3600}]}]`,
		`hooks.state={"a.b:0"={trusted_hash="sha256:1"},"c:0"={trusted_hash="sha256:2"},"d:0"={trusted_hash="sha256:3"}}`,
		"--ask-for-approval\non-request", "check_for_update_on_startup=false"} {
		if !strings.Contains(all, w) {
			t.Errorf("no %s in\n%s", w, all)
		}
	}
	if strings.Contains(all, "sha256:9") || strings.Contains(all, "bypass") {
		t.Errorf("a hook of the repository is trusted:\n%s", all)
	}
	in.SessionID, in.Resume = codexID, true
	if argv, err = (codexThread{}).Plan(bin, in); err != nil || !slices.Equal(argv[:3], []string{bin, "resume", codexID}) {
		t.Errorf("resume: %v %v", argv, err)
	}
	for _, bad := range []ThreadLaunch{{Auto: true}, {SessionID: codexID}, {Resume: true}, {Resume: true, SessionID: "--last"}} {
		if argv, err := (codexThread{}).Plan(bin, bad); err == nil {
			t.Errorf("%+v gave %v", bad, argv)
		}
	}
	script(`{"id":2,"result":{"data":[{"hooks":[]}]}}`)
	if argv, err := (codexThread{}).Plan(bin, ThreadLaunch{Hook: "h"}); err == nil {
		t.Errorf("without its hooks it would not work, but gave %v", argv)
	}
}

func TestCodexHooks(t *testing.T) {
	d := codexDialect{}
	e, file, _ := d.hook([]byte(`{"hook_event_name":"SessionStart","session_id":"s1","transcript_path":"/t","source":"startup"}`))
	if file != "/t" || len(e) != 1 || e[0].Type != EventSession || e[0].Session != "s1" {
		t.Errorf("start: %+v %s", e, file)
	}
	e, _, _ = d.hook([]byte(`{"hook_event_name":"UserPromptSubmit","session_id":"s1","transcript_path":"/t","turn_id":"t1","prompt":"[thr:k1]\nhi"}`))
	if len(e) != 2 || e[0].Origin != "message" || !slices.Equal(e[1].Keys, []string{"k1"}) {
		t.Errorf("prompt: %+v", e)
	}
	e, file, _ = d.hook([]byte(`{"hook_event_name":"SessionStart","session_id":"s2","transcript_path":"/t2","agent_id":"helper"}`))
	if file != "" || slices.ContainsFunc(e, func(e Event) bool { return e.Type == EventSession || e.Agent == "" }) {
		t.Errorf("a subagent must not change the conversation: %+v %s", e, file)
	}

	for _, side := range []string{`{"hook_event_name":"SessionStart","session_id":"s3","transcript_path":null,"source":"fork"}`,
		`{"hook_event_name":"UserPromptSubmit","session_id":"s3","transcript_path":null,"prompt":"hi"}`} {
		if e, file, _ := d.hook([]byte(side)); len(e) != 0 || file != "" {
			t.Errorf("a side conversation is not followed: %+v %s", e, file)
		}
	}

	ask := []byte(`{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"rm a.txt","description":"Remove it?"}}`)
	r := codexThread{}.HookRequest(ask)
	if r == nil || r.Kind != "permission" || r.Title != "Bash" || r.Detail != "rm a.txt" || r.ToolID != "" {
		t.Errorf("request %+v", r)
	}
	if (codexThread{}).HookRequest([]byte(`{"hook_event_name":"UserPromptSubmit"}`)) != nil {
		t.Error("a prompt asks nothing")
	}
	for decision, want := range map[string]string{"allow": "allow", "deny": "deny", "": "deny", AskInText: "deny"} {
		out, err := codexThread{}.HookAnswer(ask, Answer{Decision: decision})
		var got struct {
			HookSpecificOutput struct{ Decision struct{ Behavior string } }
		}
		if err != nil || json.Unmarshal(out, &got) != nil || got.HookSpecificOutput.Decision.Behavior != want {
			t.Errorf("%q gave %s %v", decision, out, err)
		}
	}
}

func TestCodexScreens(t *testing.T) {
	const box, foot = "\x1b[1m›\x1b[0m\x1b[39m\x1b[49m ", "\n\n  \x1b[38;2;1;2;3mGPT-5.5 low\x1b[39m · /work\n"
	const earlier = "\x1b[1;2m\x1b[39m› \x1b[0m\x1b[48;2;68;68;68m[thr:k0]\n  earlier\x1b[0m\n\n"
	for name, x := range map[string]struct {
		capture string
		want    screen
	}{
		"empty":  {earlier + box + "\x1b[2mAsk Codex to do anything\n\x1b[0m" + foot, screen{input: true}},
		"draft":  {earlier + box + "[thr:k1]\n  hi" + foot, screen{input: true, draft: "› [thr:k1]\n  hi\n\n  GPT-5.5 low · /work"}},
		"pasted": {box + "\x1b[38;5;6m[Pasted Content 3019 chars]" + foot, screen{input: true, draft: "› [Pasted Content 3019 chars]\n\n  GPT-5.5 low · /work"}},
		"line":   {box + "\n  below an empty line" + foot, screen{input: true, draft: "› \n  below an empty line\n\n  GPT-5.5 low · /work"}},
		"dialog": {earlier + "Run it?\n\n\x1b[1;7m› 1. Yes, proceed (y)\n\x1b[0m  2. No", screen{blocked: `codex asks a question, and its first answer is "Yes, proceed (y)"`}},
		"login":  {"Welcome\n\x1b[1m> 1. Sign in with ChatGPT\x1b[0m\n  2. Other", screen{blocked: "codex is not signed in"}},
		"side":   {box + "\x1b[2mAsk a follow-up question\n\x1b[0m" + foot + "  ? for shortcuts · Side from main thread · ^/ to switch · ^c to close", screen{blocked: "a side conversation is open in codex: close it with Ctrl-c"}},
		"busy":   {earlier + "Working", screen{}},
		"none":   {"", screen{}},
	} {
		if got := (codexDialect{}).screen(x.capture); !reflect.DeepEqual(got, x.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, x.want)
		}
	}
}

func TestCodexFindsAConversation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	day := filepath.Join(home, "sessions", "2026", "12", "31")
	file := filepath.Join(day, "rollout-2026-12-31T10-00-00-"+codexID+".jsonl")
	os.MkdirAll(day, 0o700)
	os.WriteFile(file, nil, 0o600)
	if got, err := (codexThread{}).SessionFile(codexID); got != file || err != nil {
		t.Errorf("got %q %v", got, err)
	}
	for _, id := range []string{"", "*", "../x"} {
		if got, _ := (codexThread{}).SessionFile(id); got != "" {
			t.Errorf("%q found %s", id, got)
		}
		if pid := (codexThread{}).OpenBy(id); pid != 0 {
			t.Errorf("%q is open in %d", id, pid)
		}
	}
	if pid := (codexThread{}).OpenBy(codexID); pid != 0 {
		t.Errorf("open in %d", pid)
	}
	os.MkdirAll(filepath.Join(home, "thread-writer-locks"), 0o700)
	lock, err := os.Create(filepath.Join(home, "thread-writer-locks", codexID+".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if pid := (codexThread{}).OpenBy(codexID); pid != os.Getpid() {
		t.Errorf("open in %d, not %d", pid, os.Getpid())
	}
}

func TestCodexPreflight(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	program := func(version string, login string) string {
		bin := filepath.Join(home, "codex")
		os.WriteFile(bin, []byte("#!/bin/sh\n[ \"$1\" = login ] && exit "+login+"\necho codex-cli "+version+"\n"), 0o700)
		return bin
	}
	check := func(version, login string) (Readiness, error) {
		return codexThread{}.Preflight(context.Background(), program(version, login))
	}
	if r, err := check("0.170.0", "0"); err != nil || !r.Ready || r.Version != "0.170.0" {
		t.Errorf("%+v %v", r, err)
	}
	if r, err := check("0.171.2", "1"); err != nil || r.Ready || r.Reason == "" {
		t.Errorf("without a sign-in: %+v %v", r, err)
	}
	os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_provider = \"mine\"\n"), 0o600)
	if r, err := check("0.170.0", "1"); err != nil || !r.Ready {
		t.Errorf("with a provider of its own: %+v %v", r, err)
	}
	if _, err := check("0.99.0", "0"); err == nil {
		t.Error("an old version must be refused")
	}
	if _, err := check("1.0.0", "0"); err != nil {
		t.Error(err)
	}
}
