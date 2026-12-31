package acp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

// These tests run the built `vibecast acp` as a client does, over stdin and stdout, with a fake
// agent in a real tmux.

var testRoot, binDir string

const patience = 25 * time.Second

func TestMain(m *testing.M) {
	os.Exit(func() int {
		// State may not be in memory, and /tmp often is.
		base := os.Getenv("VIBECAST_TEST_DIR")
		if base == "" {
			base, _ = os.UserCacheDir()
		}
		os.MkdirAll(base, 0o700)
		var err error
		if testRoot, err = os.MkdirTemp(base, "acp-test-"); err != nil {
			fmt.Println(err)
			return 1
		}
		defer os.RemoveAll(testRoot)
		if binDir = os.Getenv("VIBECAST_TEST_BIN"); binDir != "" { // a folder with both programs, already built
			return m.Run()
		}
		binDir = filepath.Join(testRoot, "bin")
		for out, pkg := range map[string]string{"vibecast": "../..", "vibecast-fake-agent": "../../tools/fake-agent"} {
			if b, err := exec.Command("go", "build", "-buildvcs=false", "-o", filepath.Join(binDir, out), pkg).CombinedOutput(); err != nil {
				fmt.Printf("%s\n%v\n", b, err)
				return 1
			}
		}
		return m.Run()
	}())
}

// fixture is a machine of its own: a state folder, a fake agent's home and a work folder.
type fixture struct {
	t                         *testing.T
	root, home, agent, folder string
	env                       []string
	late                      bool // see namesItself
}

func setup(t *testing.T, env ...string) *fixture {
	t.Helper()
	root, err := os.MkdirTemp(testRoot, "t")
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, root: root, home: filepath.Join(root, "home"), agent: filepath.Join(root, "agent"), folder: filepath.Join(root, "work"), env: env}
	for _, d := range []string{f.home, f.agent, f.folder} {
		os.MkdirAll(d, 0o700)
	}
	if os.Getenv("VIBECAST_TEST_NAMES_ITSELF") != "" { // all tests, with the other kind of agent
		f.namesItself()
	}
	t.Cleanup(func() {
		for _, s := range f.sockets() {
			f.tmuxAt(s, "kill-server")
		}
		for pid := range f.processes() { // a socket that was removed finds nobody
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return f
}

// namesItself gives the agent the habit of choosing the ids of its conversations, and of telling
// them only with the first message.
func (f *fixture) namesItself() {
	f.late = true
	f.put(filepath.Join(f.agent, "names-itself"), "")
}

// conversation is what the agent calls the session's newest one, "" when that is not known.
func (f *fixture) conversation(session string) string {
	f.t.Helper()
	r, err := readRecord(f.sessionDir(session))
	if err != nil {
		f.t.Fatal(err)
	}
	return r.last().ID
}

func (f *fixture) sockets() []string {
	s, _ := filepath.Glob(filepath.Join(f.home, ".vibecast", "acp", "thr_*", "tmux"))
	return s
}

func (f *fixture) sessionDir(id string) string {
	return filepath.Join(f.home, ".vibecast", "acp", folderName("fake", id))
}

// tmuxAt runs from inside the folder, because a socket's path has room for only 107 bytes.
func (f *fixture) tmuxAt(socket string, args ...string) string {
	c := exec.Command("tmux", append([]string{"-S", filepath.Base(socket)}, args...)...)
	c.Dir = filepath.Dir(socket)
	c.Env = append(os.Environ(), "TMUX=", "TERM=xterm-256color")
	out, _ := c.CombinedOutput()
	return string(out)
}

func (f *fixture) terminal(id string, args ...string) string {
	return f.tmuxAt(filepath.Join(f.sessionDir(id), "tmux"), args...)
}

// types is a person at the session's terminal.
func (f *fixture) types(id, text string) {
	f.t.Helper()
	f.terminal(id, "send-keys", "-l", text)
	time.Sleep(200 * time.Millisecond)
	f.terminal(id, "send-keys", "Enter")
}

func (f *fixture) put(path, text string) {
	f.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) environ() []string {
	return append(append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"), "FAKE_AGENT_HOME="+f.agent, "VIBECAST_HOME="+f.home), f.env...)
}

// alive lists the test's own processes, whoever started them.
func (f *fixture) alive() []string { return slices.Sorted(maps.Values(f.processes())) }

func (f *fixture) processes() map[int]string {
	all := map[int]string{}
	dirs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, d := range dirs {
		b, _ := os.ReadFile(d)
		env, _ := os.ReadFile(filepath.Join(filepath.Dir(d), "environ"))
		if line := strings.ReplaceAll(string(b), "\x00", " "); line != "" &&
			(strings.Contains(line, f.root) || bytes.Contains(env, []byte("FAKE_AGENT_HOME="+f.agent+"\x00"))) {
			pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(d)))
			all[pid] = line
		}
	}
	return all
}

func (f *fixture) eventually(what string, ok func() bool) {
	f.t.Helper()
	for end := time.Now().Add(patience); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			f.t.Fatalf("never: %s", what)
		}
	}
}

// ── The client ───────────────────────────────────────────────────────────────

type obj = map[string]any

type message struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage
	Result json.RawMessage
	Error  *struct {
		Code    int
		Message string
		Data    map[string]any
	}
}

type update struct {
	SessionID string
	Update    struct {
		SessionUpdate, MessageID, ToolCallID, Name, Title, Kind, Status, State, StopReason, Severity, Description string

		Content []obj
		Error   *struct {
			Code    int
			Message string
			Data    map[string]any
		}
	}
}

type client struct {
	*fixture
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    io.ReadCloser
	exited chan struct{}
	next   int
	from   int // what wait looks at next

	mu   sync.Mutex
	got  []message
	wire bytes.Buffer
	errs bytes.Buffer
}

type locked struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l locked) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (f *fixture) start(args ...string) *client {
	f.t.Helper()
	c := &client{fixture: f, exited: make(chan struct{})}
	c.cmd = exec.Command(filepath.Join(binDir, "vibecast"), append([]string{"acp", "--agent", "fake"}, args...)...)
	c.cmd.Env, c.cmd.Dir = f.environ(), f.root
	c.in, _ = c.cmd.StdinPipe()
	c.out, _ = c.cmd.StdoutPipe()
	c.cmd.Stderr = locked{&c.mu, &c.errs}
	if err := c.cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	read := make(chan struct{})
	go func() {
		defer close(read)
		r := bufio.NewReader(c.out)
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				var m message
				var envelope struct{ JSONRPC string }
				bad := !utf8.Valid(line) || json.Unmarshal(line, &m) != nil || json.Unmarshal(line, &envelope) != nil || envelope.JSONRPC != "2.0" || !bytes.HasSuffix(line, []byte("\n"))
				c.mu.Lock()
				fmt.Fprintf(&c.wire, "< %s", line)
				c.got = append(c.got, m)
				c.mu.Unlock()
				if bad {
					f.t.Errorf("this is not the protocol: %q", line)
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		<-read
		c.cmd.Wait()
		close(c.exited)
	}()
	f.t.Cleanup(func() {
		c.in.Close()
		select {
		case <-c.exited:
		case <-time.After(10 * time.Second):
			c.cmd.Process.Kill()
			f.t.Error("vibecast acp did not end with its client")
		}
		c.mu.Lock()
		if strings.Contains(c.errs.String(), "DATA RACE") { // when it was built with -race
			f.t.Error("vibecast acp has a data race")
		}
		c.mu.Unlock()
		if f.t.Failed() {
			c.mu.Lock()
			f.t.Logf("wire:\n%s\nstderr:\n%s", c.wire.String(), c.errs.String())
			c.mu.Unlock()
		}
	})
	return c
}

func (c *client) raw(line string) {
	c.mu.Lock()
	fmt.Fprintf(&c.wire, "> %s\n", line)
	c.mu.Unlock()
	io.WriteString(c.in, line+"\n")
}

func (c *client) send(m obj) {
	m["jsonrpc"] = "2.0"
	b, _ := json.Marshal(m)
	c.raw(string(b))
}

func (c *client) notify(method string, params obj) { c.send(obj{"method": method, "params": params}) }

func (c *client) call(method string, params obj) (id int) {
	c.next++
	c.send(obj{"id": c.next, "method": method, "params": params})
	return c.next
}

func (c *client) find(from int, ok func(m message) bool) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := from; i < len(c.got); i++ {
		if ok(c.got[i]) {
			return i
		}
	}
	return -1
}

func (c *client) at(i int) message {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.got[i]
}

func (c *client) answered(id any) bool {
	return c.find(0, func(m message) bool { return m.Method == "" && string(m.ID) == fmt.Sprint(id) }) >= 0
}

// answer waits for the answer to a call. It does not move what wait looks at.
func (c *client) answer(id any) message {
	c.t.Helper()
	c.eventually(fmt.Sprintf("an answer to %v", id), func() bool { return c.answered(id) })
	return c.at(c.find(0, func(m message) bool { return m.Method == "" && string(m.ID) == fmt.Sprint(id) }))
}

func (c *client) do(method string, params obj) message {
	c.t.Helper()
	return c.answer(c.call(method, params))
}

func (c *client) wants(code int, m message) message {
	c.t.Helper()
	if m.Error == nil || m.Error.Code != code || m.Error.Message == "" {
		c.t.Errorf("want error %d, got %s %+v", code, m.Result, m.Error)
	}
	return m
}

func (c *client) ok(m message) obj {
	c.t.Helper()
	var o obj
	if m.Error != nil || json.Unmarshal(m.Result, &o) != nil {
		c.t.Fatalf("it failed: %+v", m.Error)
	}
	return o
}

// wait returns the next message that fits, and later calls look at what came after it.
func (c *client) wait(what string, ok func(m message) bool) message {
	c.t.Helper()
	i := -1
	c.eventually(what, func() bool { i = c.find(c.from, ok); return i >= 0 })
	c.from = i + 1
	return c.at(i)
}

func updateOf(m message) (u update, ok bool) {
	return u, m.Method == "session/update" && json.Unmarshal(m.Params, &u) == nil
}

func (c *client) update(what string, ok func(u update) bool) update {
	c.t.Helper()
	u, _ := updateOf(c.wait(what, func(m message) bool { u, is := updateOf(m); return is && ok(u) }))
	return u
}

// idle waits for the end of the work and returns how it ended.
func (c *client) idle() string {
	c.t.Helper()
	return c.update("idle", func(u update) bool { return u.Update.State == "idle" }).Update.StopReason
}

func (c *client) says(text string) update {
	c.t.Helper()
	return c.update("the agent says "+text, func(u update) bool {
		return u.Update.SessionUpdate == "agent_message" && strings.Contains(textOf(u), text)
	})
}

func (c *client) request(method string) (id any, params obj) {
	c.t.Helper()
	m := c.wait(method, func(m message) bool { return m.Method == method && m.ID != nil })
	json.Unmarshal(m.ID, &id)
	json.Unmarshal(m.Params, &params)
	return id, params
}

func (c *client) reply(id any, result obj) { c.send(obj{"id": id, "result": result}) }

func (c *client) permit(id any, option string) {
	c.reply(id, obj{"outcome": obj{"outcome": "selected", "optionId": option}})
}

func textOf(u update) string {
	var b strings.Builder
	for _, block := range u.Update.Content {
		s, _ := block["text"].(string)
		b.WriteString(s)
	}
	return b.String()
}

func hello(capabilities obj) obj {
	return obj{"protocolVersion": 2, "info": obj{"name": "test", "version": "1"}, "capabilities": capabilities}
}

func (c *client) greet() *client {
	c.t.Helper()
	c.ok(c.do("initialize", hello(obj{"elicitation": obj{"form": obj{}}})))
	return c
}

func (c *client) open() string {
	c.t.Helper()
	id, _ := c.ok(c.do("session/new", obj{"cwd": c.folder}))["sessionId"].(string)
	if id == "" {
		c.t.Fatal("no session id")
	}
	return id
}

func (c *client) resume(session string) message {
	c.t.Helper()
	c.from = len(c.all())
	return c.do("session/resume", obj{"sessionId": session, "cwd": c.folder, "replayFrom": obj{"type": "start"}})
}

func said(session, text string) obj {
	return obj{"sessionId": session, "prompt": []obj{{"type": "text", "text": text}}}
}

func with(o obj, key string, value any) obj { o[key] = value; return o }

// say sends a prompt and returns its message's id.
func (c *client) say(session, text string) string {
	c.t.Helper()
	id, _ := c.ok(c.do("session/prompt", said(session, text)))["messageId"].(string)
	return id
}

func (c *client) all() []message {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.got)
}

// story is the conversation in one word for each update, from a message on.
func (c *client) story(from int, session string) (lines []string) {
	for _, m := range c.all()[from:] {
		u, ok := updateOf(m)
		if !ok || u.SessionID != session {
			continue
		}
		v := u.Update
		switch v.SessionUpdate {
		case "user_message", "agent_message":
			lines = append(lines, v.SessionUpdate+" "+textOf(u))
		case "tool_call_update":
			lines = append(lines, "tool "+v.Name+" "+v.Status)
		case "state_update":
			lines = append(lines, strings.TrimSpace(v.State+" "+v.StopReason))
		case "session_info_update":
			lines = append(lines, "info "+v.Title)
		default:
			lines = append(lines, v.SessionUpdate)
		}
	}
	return lines
}

// conversation is what the client has when it puts all updates together: ids, texts and final states.
func (c *client) conversation(from int, session string) (out []string) {
	index := map[string]int{}
	for _, m := range c.all()[from:] {
		u, ok := updateOf(m)
		if !ok || u.SessionID != session {
			continue
		}
		v := u.Update
		id, line := v.MessageID, v.SessionUpdate+" "+v.MessageID+" "+textOf(u)
		if v.ToolCallID != "" {
			id, line = v.ToolCallID, "tool "+v.ToolCallID+" "+v.Name+" "+v.Title+" "+v.Status
		}
		if id == "" {
			continue
		}
		if i, had := index[id]; had {
			out[i] = line
		} else {
			index[id] = len(out)
			out = append(out, line)
		}
	}
	return out
}

func (c *client) wantStory(from int, session string, want ...string) {
	c.t.Helper()
	if got := c.story(from, session); !slices.Equal(got, want) {
		c.t.Errorf("got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// leave is the client going away. It returns when the process has ended.
func (c *client) leave() time.Duration {
	c.t.Helper()
	at := time.Now()
	c.in.Close()
	c.gone()
	return time.Since(at)
}

func (c *client) gone() {
	c.t.Helper()
	select {
	case <-c.exited:
	case <-time.After(patience):
		c.t.Fatal("vibecast acp still runs")
	}
}

func (c *client) kill() {
	c.t.Helper()
	c.cmd.Process.Signal(syscall.SIGKILL)
	c.gone()
}
