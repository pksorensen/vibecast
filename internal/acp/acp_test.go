package acp

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestInitialize(t *testing.T) {
	f := setup(t)
	c := f.start()
	c.wants(-32600, c.do("session/list", obj{}))
	for _, bad := range []obj{
		{}, {"protocolVersion": "2", "info": obj{"name": "x", "version": "1"}}, {"protocolVersion": 2.5, "info": obj{"name": "x", "version": "1"}},
		{"protocolVersion": -1}, {"protocolVersion": 70000}, {"protocolVersion": 2}, {"protocolVersion": 2, "info": obj{"name": "x"}},
		{"protocolVersion": 2, "info": obj{"name": "x", "version": "1"}, "capabilities": 5},
	} {
		c.wants(-32602, c.do("initialize", bad))
	}
	if m := c.wants(-32022, c.do("initialize", with(hello(obj{}), "protocolVersion", 1))); m.Error.Data["requested"] != 1.0 {
		t.Errorf("data %v", m.Error.Data)
	}
	c.ok(c.do("initialize", with(hello(nil), "protocolVersion", 3))) // a newer client gets our version
	got := c.ok(c.do("initialize", hello(obj{})))
	if got["protocolVersion"] != 2.0 || got["info"].(obj)["name"] != "vibecast" {
		t.Errorf("got %v", got)
	}
	if b, _ := json.Marshal(got["capabilities"]); string(b) != `{"session":{}}` {
		t.Errorf("capabilities %s", b)
	}
	c.ok(c.do("session/list", obj{}))
	c.wants(-32600, c.do("initialize", hello(obj{})))
}

func TestFraming(t *testing.T) {
	c := setup(t).start().greet()
	for _, x := range []struct {
		line string
		id   string
		code int
	}{
		{`{"jsonrpc":"2.0","id":7,`, "null", -32700},
		{`[{"jsonrpc":"2.0","id":7,"method":"session/list"}]`, "null", -32600},
		{"{\"jsonrpc\":\"2.0\",\"id\":\"\xff\",\"method\":\"session/list\"}", "null", -32700},
		{`5`, "null", -32600},
		{`{"jsonrpc":"2.0","id":null,"method":"session/list"}`, "null", -32600},
		{`{"jsonrpc":"2.0","id":1.5,"method":"session/list"}`, "null", -32600},
		{`{"jsonrpc":"2.0","id":{},"method":"session/list"}`, "null", -32600},
		{`{"id":"a","method":"session/list"}`, `"a"`, -32600},
		{`{"jsonrpc":"2.0","id":"b"}`, `"b"`, -32600},
		{`{"jsonrpc":"2.0","id":"c","method":3}`, `"c"`, -32600},
		{`{"jsonrpc":"2.0","id":"d","method":"session/unheard_of"}`, `"d"`, -32601},
		{`{"jsonrpc":"2.0","id":"e","method":"session/fork","params":{}}`, `"e"`, -32601},
		{`{"jsonrpc":"2.0","id":"f","method":"session/prompt","params":[1]}`, `"f"`, -32602},
		{`{"jsonrpc":"2.0","id":"g","method":"session/prompt"}`, `"g"`, -32602},
	} {
		n := len(c.all())
		c.raw(x.line)
		c.eventually("an answer to "+x.line, func() bool { return len(c.all()) > n })
		if m := c.at(n); m.Error == nil || m.Error.Code != x.code || string(m.ID) != x.id && !(x.id == "null" && m.ID == nil) {
			t.Errorf("%s: got id %s, %+v", x.line, m.ID, m.Error)
		}
	}
	// None of these has an answer.
	n := len(c.all())
	c.raw("")
	c.raw("  ")
	c.raw(`{"jsonrpc":"2.0","method":"session/unheard_of","params":{}}`)
	c.raw(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"nobody"}}`)
	c.raw(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":99}}`)
	c.raw(`{"jsonrpc":"2.0","id":"vibecast-9","result":{}}`)
	c.raw(`{"jsonrpc":"2.0","id":"nobody","error":{"code":1,"message":"x"}}`)
	c.raw(`{"jsonrpc":"2.0","id":"last","method":"session/list","params":{"_meta":{"x":1},"unknown":true}}`)
	c.answer(`"last"`)
	if got := len(c.all()) - n; got != 1 {
		t.Errorf("%d answers, want 1", got)
	}
}

func TestAPromptAndItsTool(t *testing.T) {
	c := setup(t).start().greet()
	s := c.open()
	n := len(c.all())
	id := c.say(s, "tool 0.4")
	if how := c.idle(); how != "end_turn" {
		t.Errorf("ended %s", how)
	}
	c.wantStory(n, s, "user_message tool 0.4", "info tool 0.4", "running", "tool sleep in_progress", "tool sleep completed", "agent_message tool finished", "idle end_turn")
	if got := c.conversation(n, s); !strings.Contains(got[0], id) {
		t.Errorf("the message has another id than %s: %v", id, got)
	}

	// The blocks come back as they were sent, and the agent gets them as text.
	n = len(c.all())
	blocks := []any{obj{"type": "text", "text": "look at\nthis <b>& that"}, obj{"type": "resource_link", "name": "a file", "uri": "file:///a%20b.txt"}}
	c.ok(c.do("session/prompt", obj{"sessionId": s, "prompt": blocks}))
	u := c.update("the message", func(u update) bool { return u.Update.SessionUpdate == "user_message" })
	want, _ := json.Marshal(blocks)
	if got, _ := json.Marshal(u.Update.Content); !bytes.Equal(got, want) {
		t.Errorf("content %s, want %s", got, want)
	}
	c.says("[a file](file:///a%20b.txt)")
	c.idle()

	n = len(c.all())
	c.say(s, "fail")
	c.idle()
	c.wantStory(n, s, "user_message fail", "running", "tool shell in_progress", "tool shell failed", "agent_message it failed", "idle end_turn")
}

func TestBadParams(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	file := filepath.Join(f.root, "file")
	f.put(file, "")
	text := []obj{{"type": "text", "text": "hi"}}
	for _, x := range []struct {
		method string
		params obj
		code   int
	}{
		{"session/new", obj{}, -32602},
		{"session/new", obj{"cwd": "work"}, -32602},
		{"session/new", obj{"cwd": filepath.Join(f.root, "missing")}, -32602},
		{"session/new", obj{"cwd": file}, -32602},
		{"session/new", obj{"cwd": f.folder, "mcpServers": []obj{{"name": "x"}}}, -32602},
		{"session/new", obj{"cwd": f.folder, "systemPrompt": "x"}, -32602},
		{"session/resume", obj{"cwd": f.folder}, -32602},
		{"session/resume", obj{"sessionId": s, "cwd": f.root}, -32602},
		{"session/resume", obj{"sessionId": s, "cwd": f.folder, "replayFrom": obj{"type": "middle"}}, -32602},
		{"session/resume", obj{"sessionId": "nobody", "cwd": f.folder}, -32002},
		{"session/prompt", obj{"prompt": text}, -32602},
		{"session/prompt", obj{"sessionId": s}, -32602},
		{"session/prompt", obj{"sessionId": s, "prompt": []obj{}}, -32602},
		{"session/prompt", obj{"sessionId": s, "prompt": []obj{{"type": "image", "data": "x", "mimeType": "image/png"}}}, -32602},
		{"session/prompt", obj{"sessionId": s, "prompt": []obj{{"type": "text"}}}, -32602},
		{"session/prompt", obj{"sessionId": s, "prompt": text, "idempotencyKey": ""}, -32602},
		{"session/prompt", obj{"sessionId": s, "prompt": text, "idempotencyKey": strings.Repeat("x", 256)}, -32602},
		{"session/prompt", obj{"sessionId": "nobody", "prompt": text}, -32002},
		{"session/list", obj{"cwd": "work"}, -32602},
		{"session/list", obj{"cursor": "x"}, -32602},
		{"session/close", obj{}, -32602},
	} {
		if m := c.do(x.method, x.params); m.Error == nil || m.Error.Code != x.code {
			t.Errorf("%s %v: got %s %+v", x.method, x.params, m.Result, m.Error)
		} else if x.code == -32002 && m.Error.Data["sessionId"] != "nobody" {
			t.Errorf("data %v", m.Error.Data)
		}
	}
	// What we do not offer is not an error where the protocol says so.
	c.ok(c.do("session/resume", obj{"sessionId": s, "cwd": f.folder, "mcpServers": []obj{}, "additionalDirectories": []string{"/x"}, "replayFrom": nil}))
}

func TestPermission(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	n := len(c.all())
	c.say(s, "guard echo hi > proof")
	id, params := c.request("session/request_permission")
	call := params["subject"].(obj)["toolCall"].(obj)
	if params["sessionId"] != s || call["toolCallId"] == "" || params["description"] != "echo hi > proof" {
		t.Errorf("asked %v", params)
	}
	if in, _ := call["rawInput"].(obj); in["command"] != "echo hi > proof" {
		t.Errorf("the client is not shown what it allows: %v", call)
	}
	c.update("requires_action", func(u update) bool { return u.Update.State == "requires_action" })
	c.permit(id, "allow-once")
	c.idle()
	c.wantStory(n, s, "user_message guard echo hi > proof", "info guard echo hi > proof", "running", "tool shell in_progress", "requires_action", "running", "tool shell completed", "agent_message allowed: ", "idle end_turn")
	if b, _ := os.ReadFile(filepath.Join(f.folder, "proof")); string(b) != "hi\n" {
		t.Errorf("proof %q", b)
	}

	for _, answer := range []obj{
		{"result": obj{"outcome": obj{"outcome": "selected", "optionId": "reject-once"}}},
		{"result": obj{"outcome": obj{"outcome": "selected", "optionId": "made-up"}}},
		{"result": obj{"outcome": obj{"outcome": "cancelled"}}},
		{"error": obj{"code": -32601, "message": "what?"}},
	} {
		n = len(c.all())
		c.say(s, "guard touch never")
		id, _ := c.request("session/request_permission")
		c.send(with(answer, "id", id))
		if how := c.idle(); how != "end_turn" {
			t.Errorf("ended %s", how)
		}
		c.wantStory(n, s, "user_message guard touch never", "running", "tool shell in_progress", "requires_action", "tool shell failed", "running", "agent_message not allowed", "idle end_turn")
	}
	if _, err := os.Stat(filepath.Join(f.folder, "never")); err == nil {
		t.Error("it ran without a yes")
	}
}

// ask names no tool call, and the client must be told of one before it is asked.
func TestPermissionForAToolNobodyHasSeen(t *testing.T) {
	c := setup(t).start().greet()
	s := c.open()
	c.say(s, "ask true")
	u := c.update("the tool", func(u update) bool { return u.Update.SessionUpdate == "tool_call_update" })
	id, params := c.request("session/request_permission")
	if got := params["subject"].(obj)["toolCall"].(obj)["toolCallId"]; got != u.Update.ToolCallID {
		t.Errorf("asked about %v, told of %s", got, u.Update.ToolCallID)
	}
	c.permit(id, "allow-once")
	c.idle()
	if got := c.conversation(0, s); !strings.HasSuffix(got[1], "completed") {
		t.Errorf("the tool stays open: %v", got)
	}
}

func TestPermissionAnsweredInTheTerminal(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	c.say(s, "guard touch proof")
	id, _ := c.request("session/request_permission")
	time.Sleep(300 * time.Millisecond)
	f.terminal(s, "send-keys", "Enter")
	c.wait("the request is taken back", func(m message) bool {
		var p struct{ RequestID any }
		json.Unmarshal(m.Params, &p)
		return m.Method == "$/cancel_request" && p.RequestID == id
	})
	c.permit(id, "reject-once") // too late, and without effect
	if how := c.idle(); how != "end_turn" {
		t.Errorf("ended %s", how)
	}
	if _, err := os.Stat(filepath.Join(f.folder, "proof")); err != nil {
		t.Error(err)
	}
}

func TestAPermissionOfASubagentAfterTheTurn(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	c.say(s, "helper touch proof")
	c.idle()
	n := len(c.all())
	id, _ := c.request("session/request_permission")
	c.permit(id, "allow-once")
	c.eventually("the helper did it", func() bool { _, err := os.Stat(filepath.Join(f.folder, "proof")); return err == nil })
	c.update("the tool ends", func(u update) bool { return u.Update.Status == "completed" })
	for _, line := range c.story(n, s) {
		if strings.HasPrefix(line, "requires_action") || strings.HasPrefix(line, "running") {
			t.Errorf("a subagent's work is not the turn's: %v", c.story(n, s))
			break
		}
	}
	c.say(s, "and on")
	c.says("heard: and on")
}

func TestQuestion(t *testing.T) {
	c := setup(t).start().greet()
	s := c.open()
	n := len(c.all())
	c.say(s, "question")
	id, params := c.request("elicitation/create")
	schema, _ := json.Marshal(params["requestedSchema"])
	if want := `{"properties":{"q1":{"description":"Tea or coffee?","oneOf":[{"const":"Tea","title":"Tea"},{"const":"Coffee","title":"Coffee"}],"type":"string"}},"required":["q1"],"type":"object"}`; string(schema) != want || params["mode"] != "form" || params["sessionId"] != s || params["message"] == "" {
		t.Errorf("asked %v\n%s", params, schema)
	}
	c.reply(id, obj{"action": "accept", "content": obj{"q1": "Coffee"}})
	c.says("you chose Coffee")
	c.idle()
	c.wantStory(n, s, "user_message question", "info question", "running", "requires_action", "running", "agent_message you chose Coffee", "idle end_turn")

	c.say(s, "question")
	id, _ = c.request("elicitation/create")
	c.reply(id, obj{"action": "decline"})
	c.says("you chose ")
	c.idle()
}

func TestAQuestionToAClientWithoutForms(t *testing.T) {
	c := setup(t).start()
	c.ok(c.do("initialize", hello(obj{})))
	s := c.open()
	c.say(s, "question")
	c.says("So: tea or coffee?")
	if how := c.idle(); how != "end_turn" {
		t.Errorf("ended %s", how)
	}
	if c.find(0, func(m message) bool { return m.Method == "elicitation/create" }) >= 0 {
		t.Error("it was asked anyway")
	}
	c.say(s, "Tea")
	c.says("heard: Tea")
}

func TestCancel(t *testing.T) {
	c := setup(t).start().greet()
	s := c.open()
	c.notify("session/cancel", obj{"sessionId": s}) // there is nothing to stop, and no Escape either
	n := len(c.all())
	c.say(s, "tool 60")
	c.update("the tool", func(u update) bool { return u.Update.Status == "in_progress" })
	queued := c.call("session/prompt", said(s, "never typed"))
	time.Sleep(200 * time.Millisecond)
	c.notify("session/cancel", obj{"sessionId": s})
	after := c.call("session/prompt", said(s, "and then this"))
	c.wants(-32800, c.answer(queued))
	if how := c.idle(); how != "cancelled" {
		t.Errorf("ended %s", how)
	}
	c.ok(c.answer(after))
	c.says("heard: and then this")
	c.idle()
	c.wantStory(n, s, "user_message tool 60", "info tool 60", "running", "tool sleep in_progress", "tool sleep cancelled", "idle cancelled",
		"user_message and then this", "running", "agent_message heard: and then this", "idle end_turn")
}

func TestCancelWhileItAsks(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	n := len(c.all())
	c.say(s, "guard touch proof")
	id, _ := c.request("session/request_permission")
	c.update("requires_action", func(u update) bool { return u.Update.State == "requires_action" })
	c.notify("session/cancel", obj{"sessionId": s})
	c.reply(id, obj{"outcome": obj{"outcome": "cancelled"}})
	if how := c.idle(); how != "cancelled" {
		t.Errorf("ended %s", how)
	}
	c.wantStory(n, s, "user_message guard touch proof", "info guard touch proof", "running", "tool shell in_progress", "requires_action", "tool shell cancelled", "idle cancelled")
	c.say(s, "on")
	c.says("heard: on")
	if _, err := os.Stat(filepath.Join(f.folder, "proof")); err == nil {
		t.Error("it ran")
	}
}

// A hook of the person's own can hold a message for long after Enter. A cancel must still reach it.
func TestCancelBeforeTheAgentHasTheMessage(t *testing.T) {
	f := setup(t)
	f.put(filepath.Join(f.agent, "slow-submit"), "2s")
	c := f.start().greet()
	s := c.open()
	n := len(c.all())
	p := c.call("session/prompt", said(s, "busy 60"))
	time.Sleep(1200 * time.Millisecond)
	c.notify("session/cancel", obj{"sessionId": s})
	c.answer(p)
	c.eventually("it stops", func() bool { return !strings.Contains(f.terminal(s, "capture-pane", "-p"), "working") })
	time.Sleep(500 * time.Millisecond)
	os.Remove(filepath.Join(f.agent, "slow-submit"))
	c.say(s, "on")
	c.says("heard: on")
	c.idle()
	story := strings.Join(c.story(n, s), ", ")
	if strings.Contains(story, "user_message busy 60") != strings.Contains(story, "idle cancelled") {
		t.Errorf("a message that got there has a cancelled turn, and no other: %s", story)
	}
}

func TestAPromptWhileItWorks(t *testing.T) {
	c := setup(t).start().greet()
	s := c.open()
	n := len(c.all())
	c.say(s, "tool 1.5")
	second, third := c.call("session/prompt", said(s, "two")), c.call("session/prompt", said(s, "three"))
	time.Sleep(700 * time.Millisecond)
	if c.answered(second) {
		t.Error("the second was typed into the first one's turn")
	}
	c.ok(c.answer(second))
	c.ok(c.answer(third))
	c.says("heard: three")
	c.idle()
	c.wantStory(n, s, "user_message tool 1.5", "info tool 1.5", "running", "tool sleep in_progress", "tool sleep completed", "agent_message tool finished", "idle end_turn",
		"user_message two", "running", "agent_message heard: two", "idle end_turn",
		"user_message three", "running", "agent_message heard: three", "idle end_turn")
}

func TestAPromptIsTakenBack(t *testing.T) {
	c := setup(t).start().greet()
	s := c.open()
	n := len(c.all())
	first := c.call("session/prompt", said(s, "busy 1.5"))
	second := c.call("session/prompt", said(s, "never"))
	c.answer(first)
	c.notify("$/cancel_request", obj{"requestId": second})
	c.wants(-32800, c.answer(second))
	if how := c.idle(); how != "end_turn" {
		t.Errorf("the first ended %s", how)
	}
	c.say(s, "three")
	c.says("heard: three")
	c.idle()
	if story := strings.Join(c.story(n, s), ", "); strings.Contains(story, "never") {
		t.Error(story)
	}
}

func TestAPersonTypesInTheTerminal(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	n := len(c.all())
	f.types(s, "hello from here")
	c.says("heard: hello from here")
	c.idle()
	c.wantStory(n, s, "user_message hello from here", "info hello from here", "running", "agent_message heard: hello from here", "idle end_turn")
	c.say(s, "and from there")
	c.says("heard: and from there")
	c.idle()
}

// person holds the terminal with `vibecast acp attach`, inside a tmux of its own.
func (f *fixture) person(id string) (leave func()) {
	f.t.Helper()
	socket := filepath.Join(f.root, "person")
	c := exec.Command("tmux", "-S", "person", "-f", "/dev/null", "new-session", "-d", "-x", "100", "-y", "30",
		filepath.Join(binDir, "vibecast")+" acp attach "+id+" 2>attach.log || echo it ended with $? >>attach.log")
	c.Dir, c.Env = f.root, append(f.environ(), "TMUX=", "TERM=xterm-256color")
	if out, err := c.CombinedOutput(); err != nil {
		f.t.Fatalf("%v %s", err, out)
	}
	f.eventually("somebody is attached", func() bool {
		if b, _ := os.ReadFile(filepath.Join(f.root, "attach.log")); len(b) > 0 {
			f.t.Fatalf("attach: %s", b)
		}
		return strings.TrimSpace(f.terminal(id, "list-clients")) != ""
	})
	stop := func() { f.tmuxAt(socket, "kill-server") }
	f.t.Cleanup(stop)
	return stop
}

func TestAPromptWaitsForThePersonAtTheTerminal(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	leave := f.person(s)
	p := c.call("session/prompt", said(s, "after you"))
	c.update("a notice", func(u update) bool { return u.Update.SessionUpdate == "notice" && u.Update.Title != "" })
	time.Sleep(time.Second)
	if c.answered(p) {
		t.Fatal("it was typed under the person's hands")
	}
	leave()
	c.ok(c.answer(p))
	c.says("heard: after you")
}

func TestResumeHasTheSameConversation(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	c.say(s, "tool 0.2")
	c.idle()
	c.say(s, "guard touch never")
	id, _ := c.request("session/request_permission")
	c.permit(id, "reject-once")
	c.idle()
	c.say(s, "fail")
	c.idle()
	c.say(s, "tool 60")
	c.update("the tool", func(u update) bool { return u.Update.Status == "in_progress" })
	c.notify("session/cancel", obj{"sessionId": s})
	c.idle()
	f.types(s, "typed by hand")
	c.says("heard: typed by hand")
	c.idle()
	live := c.conversation(0, s)

	// The same connection, a new process with the agent gone, and one more.
	c.ok(c.resume(s))
	if got := c.conversation(c.from, s); !slices.Equal(got, live) {
		t.Errorf("replayed:\n%s\nlive:\n%s", strings.Join(got, "\n"), strings.Join(live, "\n"))
	}
	if took := c.leave(); took > 5*time.Second {
		t.Errorf("leaving took %v", took)
	}
	c = f.start().greet()
	c.wants(-32002, c.do("session/prompt", said(s, "not open yet")))
	c.ok(c.resume(s))
	story := c.story(0, s)
	if tail := story[len(story)-3:]; !slices.Equal(tail, []string{"replay_complete", "info tool 0.2", "idle"}) {
		t.Errorf("the replay ends with %v", tail)
	}
	// What the client said no to is remembered by nobody but the client: the transcript only
	// knows that the tool never ended.
	got := c.conversation(0, s)
	for i := range got {
		if i < len(live) && strings.HasSuffix(live[i], "touch never failed") {
			live[i] = strings.TrimSuffix(live[i], "failed") + "cancelled"
		}
	}
	if !slices.Equal(got, live) {
		t.Errorf("replayed:\n%s\nlive:\n%s", strings.Join(got, "\n"), strings.Join(live, "\n"))
	}
	c.say(s, "recall")
	c.idle()
}

func TestResumeWithoutReplay(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	c.say(s, "one")
	c.idle()
	c.leave()
	c = f.start().greet()
	c.ok(c.do("session/resume", obj{"sessionId": s, "cwd": f.folder}))
	c.wantStory(0, s, "info one", "idle")
}

func TestTheConnectionDropsWhileItWorks(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	first := c.say(s, "tool 5")
	c.update("the tool", func(u update) bool { return u.Update.Status == "in_progress" })
	if took := c.leave(); took > 5*time.Second {
		t.Errorf("leaving took %v", took)
	}
	c = f.start().greet()
	c.ok(c.resume(s))
	c.wantStory(0, s, "user_message tool 5", "tool sleep in_progress", "replay_complete", "info tool 5", "running")
	if got := c.conversation(0, s); !strings.Contains(got[0], first) {
		t.Errorf("another id than %s: %v", first, got)
	}
	c.says("tool finished")
	if how := c.idle(); how != "end_turn" {
		t.Errorf("ended %s", how)
	}
	c.say(s, "recall")
	c.idle()
}

func TestItFinishesWithoutAClient(t *testing.T) {
	f := setup(t)
	c := f.start("--keep", "20s").greet()
	s := c.open()
	c.say(s, "tool 1.5")
	c.update("the tool", func(u update) bool { return u.Update.Status == "in_progress" })
	c.kill() // no goodbye at all
	f.eventually("the turn ends", func() bool {
		hooks, _ := filepath.Glob(filepath.Join(f.sessionDir(s), "*", "hooks.jsonl"))
		if len(hooks) != 1 {
			return false
		}
		b, _ := os.ReadFile(hooks[0])
		return strings.Contains(string(b), `"what":"idle"`)
	})
	c = f.start().greet()
	c.ok(c.resume(s))
	c.wantStory(0, s, "user_message tool 1.5", "tool sleep completed", "agent_message tool finished", "replay_complete", "info tool 1.5", "idle")
	c.say(s, "on")
	c.says("heard: on")
}

func TestAPermissionIsAskedAgainAfterADrop(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	c.say(s, "guard touch proof")
	c.request("session/request_permission")
	c.leave()
	c = f.start().greet()
	c.ok(c.resume(s))
	c.from = 0
	c.update("requires_action", func(u update) bool { return u.Update.State == "requires_action" })
	id, _ := c.request("session/request_permission")
	// Opening it once more here must not ask twice.
	c.ok(c.do("session/resume", obj{"sessionId": s, "cwd": f.folder}))
	c.permit(id, "allow-once")
	c.says("allowed")
	c.idle()
	asked := 0
	for _, m := range c.all() {
		if m.Method == "session/request_permission" {
			asked++
		}
	}
	if asked != 1 {
		t.Errorf("asked %d times", asked)
	}
	if _, err := os.Stat(filepath.Join(f.folder, "proof")); err != nil {
		t.Error(err)
	}
}

func TestNothingIsLeftBehind(t *testing.T) {
	for name, x := range map[string]struct {
		keep, prompt string
		end          func(c *client)
	}{
		"idle":              {"30m", "hi", func(c *client) { c.in.Close() }},
		"keep 0":            {"0", "busy 60", func(c *client) { c.in.Close() }},
		"keep 1s":           {"1s", "busy 60", func(c *client) { c.in.Close() }},
		"SIGTERM":           {"30m", "hi", func(c *client) { c.cmd.Process.Signal(syscall.SIGTERM) }},
		"SIGHUP":            {"0", "busy 60", func(c *client) { c.cmd.Process.Signal(syscall.SIGHUP) }},
		"SIGKILL, keep 1s":  {"1s", "busy 60", func(c *client) { c.cmd.Process.Kill() }},
		"nobody reads":      {"0", "busy 60", func(c *client) { c.out.Close(); c.call("session/list", obj{}) }},
		"in the terminal 0": {"0", "guard true", func(c *client) { c.in.Close() }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			c := f.start("--keep", x.keep).greet()
			s := c.open()
			c.say(s, x.prompt)
			if x.prompt == "hi" {
				c.idle()
			}
			x.end(c)
			c.gone()
			var left []string
			for end := time.Now().Add(12 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
				if left = f.alive(); len(left) == 0 {
					return
				}
			}
			t.Errorf("left behind: %q", left)
		})
	}
}

func TestIdempotencyKey(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	send := func(key string) int { return c.call("session/prompt", with(said(s, "once"), "idempotencyKey", key)) }
	a, b := send("K 1"), send("K 1")
	first := c.ok(c.answer(a))["messageId"]
	if again := c.ok(c.answer(b))["messageId"]; again != first {
		t.Errorf("ids %v and %v", first, again)
	}
	c.idle()
	if again := c.ok(c.answer(send("K 1")))["messageId"]; again != first {
		t.Errorf("later it is %v", again)
	}
	if other := c.ok(c.answer(send("K 2")))["messageId"]; other == first {
		t.Error("two keys, one message")
	}
	c.idle()

	// The agent's transcript remembers it, also when the process does not, and when the person
	// has moved on to a new conversation.
	f.types(s, "/new")
	if !f.late {
		c.update("a notice", func(u update) bool { return u.Update.SessionUpdate == "notice" })
	}
	c.kill()
	c = f.start().greet()
	c.ok(c.do("session/resume", obj{"sessionId": s, "cwd": f.folder}))
	n := len(c.all())
	if again := c.ok(c.do("session/prompt", with(said(s, "once"), "idempotencyKey", "K 1")))["messageId"]; again != first {
		t.Errorf("after a restart it is %v", again)
	}
	time.Sleep(500 * time.Millisecond)
	c.wantStory(n, s)
}

func TestANewConversationInTheTerminal(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	c.say(s, "before")
	c.idle()
	f.types(s, "/new")
	c.changed(s, "after")
	c.says("heard: after")
	c.idle()
	live := c.conversation(0, s)
	c.ok(c.do("session/close", obj{"sessionId": s}))
	c.ok(c.resume(s))
	if got := c.conversation(c.from, s); !slices.Equal(got, live) || len(got) != 4 {
		t.Errorf("replayed:\n%s\nlive:\n%s", strings.Join(got, "\n"), strings.Join(live, "\n"))
	}
	c.say(s, "recall")
	c.idle()
}

// changed sends the first message after a person changed the conversation, and expects the notice.
// An agent that names its conversations itself says so only with that message.
func (c *client) changed(session, text string) {
	c.t.Helper()
	notice := func(u update) bool { return u.Update.SessionUpdate == "notice" }
	if c.late {
		time.Sleep(time.Second)
		c.call("session/prompt", said(session, text))
		c.update("a notice", notice)
		return
	}
	c.update("a notice", notice)
	c.say(session, text)
}

// What was in a conversation before the terminal came to it belongs to another session.
func TestAnotherSessionsConversationIsNotShown(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	other, s := c.open(), c.open()
	c.say(other, "a secret")
	c.idle()
	c.ok(c.do("session/close", obj{"sessionId": other}))
	c.say(s, "mine")
	c.idle()
	f.types(s, "/resume "+f.conversation(other))
	c.changed(s, "go on")
	c.says("heard: go on")
	c.idle()
	c.ok(c.do("session/close", obj{"sessionId": s}))
	c.ok(c.resume(s))
	if story := strings.Join(c.story(0, s), "\n"); strings.Contains(story, "secret") {
		t.Error(story)
	}
	if got := c.conversation(c.from, s); len(got) != 4 {
		t.Errorf("replayed %v", got)
	}
}

func TestListAndClose(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	list := func(params obj) (ids []string) {
		t.Helper()
		got := c.ok(c.do("session/list", params))["sessions"].([]any)
		for _, x := range got {
			ids = append(ids, x.(obj)["sessionId"].(string))
			if at, err := time.Parse(time.RFC3339Nano, x.(obj)["updatedAt"].(string)); err != nil || time.Since(at) > time.Minute {
				t.Errorf("updatedAt %v", x)
			}
		}
		return ids
	}
	if got := list(obj{}); got != nil {
		t.Errorf("already %v", got)
	}
	a := c.open()
	c.say(a, "one")
	c.idle()
	folder := f.folder
	f.folder = filepath.Join(f.root, "other")
	os.Mkdir(f.folder, 0o700)
	b := c.open()
	c.say(b, "two")
	c.idle()
	if got := list(obj{}); !slices.Equal(got, []string{b, a}) {
		t.Errorf("all: %v", got)
	}
	if got := list(obj{"cwd": folder}); !slices.Equal(got, []string{a}) {
		t.Errorf("of one folder: %v", got)
	}
	if got := list(obj{"cwd": f.root}); got != nil {
		t.Errorf("of the folder above: %v", got)
	}

	c.ok(c.do("session/close", obj{"sessionId": b}))
	if got := len(f.sockets()); got != 1 {
		t.Errorf("%d terminals after a close", got)
	}
	c.ok(c.do("session/close", obj{"sessionId": b}))
	c.ok(c.do("session/close", obj{"sessionId": "nobody"}))
	c.wants(-32002, c.do("session/prompt", said(b, "closed")))
	if got := list(obj{}); len(got) != 2 {
		t.Errorf("a closed session stays: %v", got)
	}
	c.ok(c.resume(b))
	c.say(b, "recall")
	c.idle()

	// The agent forgets its old conversations, and then there is nothing to resume.
	c.ok(c.do("session/close", obj{"sessionId": b}))
	os.Remove(filepath.Join(f.agent, f.conversation(b)+".talk"))
	if got := list(obj{}); !slices.Equal(got, []string{a}) {
		t.Errorf("after the transcript went: %v", got)
	}
	c.wants(-32002, c.do("session/resume", obj{"sessionId": b, "cwd": f.folder}))
}

func TestCloseWhileItWorks(t *testing.T) {
	for _, prompt := range []string{"tool 60", "guard touch never"} {
		t.Run(prompt, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			c := f.start().greet()
			s := c.open()
			n := len(c.all())
			c.say(s, prompt)
			c.update("the tool", func(u update) bool { return u.Update.Status == "in_progress" })
			tool := "tool sleep"
			want := []string{"user_message " + prompt, "info " + prompt, "running"}
			if prompt != "tool 60" {
				c.request("session/request_permission")
				c.update("requires_action", func(u update) bool { return u.Update.State == "requires_action" })
				tool = "tool shell"
			}
			queued := c.call("session/prompt", said(s, "never"))
			closing := c.call("session/close", obj{"sessionId": s})
			c.ok(c.answer(closing))
			c.wants(-32800, c.answer(queued))
			want = append(want, tool+" in_progress")
			if prompt != "tool 60" {
				want = append(want, "requires_action")
				c.wait("the request is taken back", func(m message) bool { return m.Method == "$/cancel_request" })
			}
			c.wantStory(n, s, append(want, tool+" cancelled", "idle cancelled")...)
			if last := c.all()[len(c.all())-1]; string(last.ID) != strconv.Itoa(closing) {
				t.Errorf("the answer is not the last word: %+v", last)
			}
			if len(f.sockets()) != 0 {
				t.Error("the terminal is still there")
			}
		})
	}
}

// Closing in the moment a prompt is typed must answer the prompt too.
func TestCloseRightAfterAPrompt(t *testing.T) {
	for _, wait := range []time.Duration{0, 100, 200, 300, 400} {
		t.Run(strconv.Itoa(int(wait)), func(t *testing.T) {
			t.Parallel()
			c := setup(t).start().greet()
			s := c.open()
			p := c.call("session/prompt", said(s, "busy 60"))
			time.Sleep(wait * time.Millisecond)
			c.ok(c.do("session/close", obj{"sessionId": s}))
			if !c.answered(p) {
				t.Fatal("the prompt was forgotten")
			}
			story := strings.Join(c.story(0, s), ", ")
			if got := c.answer(p); (got.Error == nil) != strings.Contains(story, "user_message") {
				t.Errorf("the prompt got %s %+v, but: %s", got.Result, got.Error, story)
			}
		})
	}
}

func TestTheAgentCrashes(t *testing.T) {
	c := setup(t).start().greet()
	s := c.open()
	c.say(s, "one")
	c.idle()
	n := len(c.all())
	c.say(s, "crash")
	u := c.update("idle", func(u update) bool { return u.Update.State == "idle" })
	if e := u.Update.Error; u.Update.StopReason != "error" || e == nil || e.Message == "" || e.Data["reason"] != "agent_ended" {
		t.Errorf("got %+v", u.Update)
	}
	c.wantStory(n, s, "user_message crash", "running", "idle error")
	c.say(s, "recall") // starts the agent again, with the same conversation
	c.says("one")
	if how := c.idle(); how != "end_turn" {
		t.Errorf("ended %s", how)
	}
}

// Enter was pressed, but the message never gets into the conversation.
func TestAMessageThatIsSwallowed(t *testing.T) {
	c := setup(t, "VIBECAST_THREAD_SUBMIT=3s").start().greet()
	s := c.open()
	c.say(s, "one")
	c.idle()
	n := len(c.all())
	m := c.wants(-32603, c.do("session/prompt", with(said(s, "swallow"), "idempotencyKey", "K")))
	if m.Error.Data["reason"] != "not_delivered" {
		t.Errorf("data %v", m.Error.Data)
	}
	c.say(s, "two")
	c.says("heard: two")
	c.idle()
	c.wantStory(n, s, "user_message two", "running", "agent_message heard: two", "idle end_turn")
}

func TestAPersonsMessageThatIsSwallowed(t *testing.T) {
	f := setup(t, "VIBECAST_THREAD_SUBMIT=2s")
	c := f.start().greet()
	s := c.open()
	f.types(s, "swallow")
	time.Sleep(500 * time.Millisecond)
	n := len(c.all())
	c.say(s, "two")
	c.says("heard: two")
	c.idle()
	if story := strings.Join(c.story(n, s), ", "); strings.Contains(story, "swallow") {
		t.Error(story)
	}
}

func TestAnAgentThatCannotStart(t *testing.T) {
	f := setup(t, "VIBECAST_THREAD_READY=3s")
	c := f.start().greet()
	for _, trap := range []string{"untrusted", "stuck"} {
		f.put(filepath.Join(f.folder, trap), "")
		m := c.wants(-32603, c.do("session/new", obj{"cwd": f.folder}))
		if m.Error.Data["reason"] != "needs_terminal" {
			t.Errorf("%s: %+v", trap, m.Error)
		}
		os.Remove(filepath.Join(f.folder, trap))
	}
	if got := c.ok(c.do("session/list", obj{}))["sessions"].([]any); len(got) != 0 {
		t.Errorf("left %v", got)
	}
	if left, _ := os.ReadDir(filepath.Join(f.home, ".vibecast", "acp")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
	c.open()
}

func TestANewSessionIsTakenBack(t *testing.T) {
	f := setup(t)
	f.put(filepath.Join(f.folder, "stuck"), "")
	c := f.start().greet()
	for _, wait := range []time.Duration{0, time.Second} {
		id := c.call("session/new", obj{"cwd": f.folder})
		time.Sleep(wait)
		c.notify("$/cancel_request", obj{"requestId": id})
		c.wants(-32800, c.answer(id))
	}
	c.eventually("nothing is left", func() bool {
		left, _ := os.ReadDir(filepath.Join(f.home, ".vibecast", "acp"))
		return len(left) == 0
	})
}

func TestSignIn(t *testing.T) {
	f := setup(t)
	signedOut := filepath.Join(f.agent, "signed-out")
	f.put(signedOut, "")
	c := f.start().greet()
	c.wants(-32000, c.do("session/new", obj{"cwd": f.folder}))
	os.Remove(signedOut)
	s := c.open()
	c.say(s, "logout")
	u := c.update("idle", func(u update) bool { return u.Update.State == "idle" })
	if u.Update.StopReason != "error" || u.Update.Error == nil || u.Update.Error.Code != -32000 {
		t.Errorf("got %+v", u.Update)
	}
	f.put(signedOut, "")
	c.wants(-32000, c.do("session/prompt", said(s, "still signed out")))
	os.Remove(signedOut)
	c.say(s, "back")
	c.says("heard: back")
}

func TestASessionHasOneOwner(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	c.say(s, "one")
	c.idle()
	d := f.start().greet()
	m := d.wants(-32603, d.do("session/resume", obj{"sessionId": s, "cwd": f.folder}))
	if m.Error.Data["reason"] != "in_use" || m.Error.Data["pid"] != float64(c.cmd.Process.Pid) {
		t.Errorf("data %v, want pid %d", m.Error.Data, c.cmd.Process.Pid)
	}
	c.ok(c.do("session/close", obj{"sessionId": s}))
	d.ok(d.do("session/resume", obj{"sessionId": s, "cwd": f.folder}))

	// And neither may two agents write one conversation.
	d.ok(d.do("session/close", obj{"sessionId": s}))
	a := exec.Command(filepath.Join(binDir, "vibecast-fake-agent"), "--hook", "true", "--resume", f.conversation(s))
	a.Env, a.Dir = f.environ(), f.folder
	hold, _ := a.StdinPipe()
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { hold.Close(); a.Process.Kill(); a.Wait() }()
	m = d.wants(-32603, d.do("session/resume", obj{"sessionId": s, "cwd": f.folder}))
	if m.Error.Data["reason"] != "in_use" || m.Error.Data["pid"] != float64(a.Process.Pid) {
		t.Errorf("data %v, want pid %d", m.Error.Data, a.Process.Pid)
	}
}

func TestSessionsDoNotWaitForEachOther(t *testing.T) {
	c := setup(t).start().greet()
	a, b := c.open(), c.open()
	c.say(a, "busy 60")
	c.say(b, "quick")
	c.says("heard: quick")
	c.notify("session/cancel", obj{"sessionId": a})
	c.update("the first is cancelled", func(u update) bool { return u.SessionID == a && u.Update.StopReason == "cancelled" })
}

func TestCommandLine(t *testing.T) {
	f := setup(t)
	run := func(args ...string) (string, int) {
		c := exec.Command(filepath.Join(binDir, "vibecast"), append([]string{"acp"}, args...)...)
		c.Env, c.Dir = f.environ(), f.root
		out, _ := c.CombinedOutput()
		return string(out), c.ProcessState.ExitCode()
	}
	c := f.start().greet()
	s := c.open()
	c.say(s, "one")
	c.idle()
	c.leave()
	if out, code := run("list", "--json"); code != 0 || !strings.Contains(out, s) || !strings.Contains(out, `"title"`) {
		t.Errorf("list: %d %s", code, out)
	}
	if out, code := run("attach", s); code != 0 || !strings.Contains(out, "vibecast-fake-agent --resume "+f.conversation(s)) {
		t.Errorf("attach: %d %s", code, out)
	}
	for _, bad := range [][]string{{"attach", "nobody"}, {"--agent", "nobody"}, {"--keep", "-1s"}, {"--keep"}, {"what"}} {
		if out, code := run(bad...); code != 1 || out == "" {
			t.Errorf("%v: %d %s", bad, code, out)
		}
	}
}

func TestNothingHereKnowsWhichAgentRuns(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, file := range files {
		b, _ := os.ReadFile(file)
		if !strings.HasSuffix(file, "_test.go") && bytes.Contains(bytes.ToLower(b), []byte("cla"+"ude")) {
			t.Errorf("%s names an agent", file)
		}
	}
	// And the core knows no version of the protocol.
	for _, file := range []string{"hub.go", "session.go", "model.go", "store.go"} {
		b, _ := os.ReadFile(file)
		for _, word := range []string{"session/", "_update", "-32", "end_turn"} {
			if bytes.Contains(b, []byte(word)) {
				t.Errorf("%s has %q in it", file, word)
			}
		}
	}
}
