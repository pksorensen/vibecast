package acp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pksorensen/vibecast/internal/agent"
)

// What happens when somebody dies, or takes something back, in the middle of something else.

// times counts how often the agent was told a text.
func (f *fixture) times(session, text string) (n int) {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.agent, f.conversation(session)+".talk"))
	if err != nil {
		f.t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		var row struct{ Who, Text string }
		if json.Unmarshal([]byte(l), &row) == nil && row.Who == "person" {
			n += strings.Count(row.Text, text)
		}
	}
	return n
}

func (f *fixture) launches(session string) int {
	gens, _ := filepath.Glob(filepath.Join(f.sessionDir(session), "gen-*"))
	return len(gens)
}

func (f *fixture) agentPid(session string) int {
	f.t.Helper()
	var p struct{ Agent agent.Process }
	f.eventually("the agent's process is written down", func() bool {
		return agent.ReadJSON(filepath.Join(f.sessionDir(session), "gen-1", "agent.json"), &p) == nil
	})
	return p.Agent.Pid
}

// journal leaves a prompt as an owner does that is killed while it types it.
func (f *fixture) journal(session, key, text string, entered bool) {
	f.t.Helper()
	blocks, _ := json.Marshal([]obj{{"type": "text", "text": text}})
	id := messageID(session, key)
	lines := []typed{{ID: id, Blocks: blocks, Gen: "gen-1", At: time.Now().UTC()}}
	if entered {
		lines = append(lines, typed{ID: id, Entered: true})
	}
	for _, l := range lines {
		b, _ := json.Marshal(l)
		if err := agent.AppendLine(filepath.Join(f.sessionDir(session), "prompts.jsonl"), b); err != nil {
			f.t.Fatal(err)
		}
	}
}

// draft puts a message in the input box, the way it is typed for the prompt, without Enter.
func (f *fixture) draft(session, key, text string) {
	f.t.Helper()
	f.terminal(session, "set-buffer", "-b", "draft", "--", agent.Compose(messageID(session, key), text))
	f.terminal(session, "paste-buffer", "-p", "-d", "-b", "draft")
	f.eventually("the draft is in the box", func() bool { return f.inBox(session, key) })
}

func (f *fixture) inBox(session, key string) bool {
	return strings.Contains(f.terminal(session, "capture-pane", "-p"), agent.IDLine(messageID(session, key)))
}

func TestKilledBeforeEnter(t *testing.T) {
	for name, x := range map[string]struct{ inBox, entered bool }{
		"before the paste":       {false, false},
		"before Enter":           {true, false},
		"in the moment of Enter": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t, "VIBECAST_THREAD_SUBMIT=30s")
			c := f.start().greet()
			s := c.open()
			c.say(s, "first")
			c.idle()
			c.kill()
			f.journal(s, "K", "once", x.entered)
			if x.inBox {
				f.draft(s, "K", "once")
			}
			c = f.start().greet()
			c.ok(c.resume(s))
			at := time.Now()
			retry, other := c.call("session/prompt", with(said(s, "once"), "idempotencyKey", "K")), c.call("session/prompt", said(s, "other"))
			if id := c.ok(c.answer(retry))["messageId"]; id != messageID(s, "K") {
				t.Errorf("the retry has the id %v", id)
			}
			c.ok(c.answer(other))
			if took := time.Since(at); took > 15*time.Second {
				t.Errorf("it took %v", took)
			}
			c.says("heard: other")
			if n := f.launches(s); n != 1 {
				t.Errorf("the agent was started %d times", n)
			}
			if n := f.times(s, "once"); n != 1 {
				t.Errorf("the agent was told %d times", n)
			}
		})
	}
}

// The screen still shows the text for a while after Enter, so it may not be typed again.
func TestKilledAfterEnter(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	c.say(s, "first")
	c.idle()
	slow := filepath.Join(f.agent, "slow-submit")
	f.put(slow, "3s")
	c.call("session/prompt", with(said(s, "once"), "idempotencyKey", "K"))
	f.eventually("Enter is pressed", func() bool {
		b, _ := os.ReadFile(filepath.Join(f.sessionDir(s), "prompts.jsonl"))
		return strings.Contains(string(b), `"entered"`)
	})
	time.Sleep(300 * time.Millisecond)
	c.kill()
	os.Remove(slow)
	c = f.start().greet()
	c.ok(c.resume(s))
	c.ok(c.do("session/prompt", with(said(s, "once"), "idempotencyKey", "K")))
	c.say(s, "other")
	c.says("heard: other")
	if n := f.times(s, "once"); n != 1 {
		t.Errorf("the agent was told %d times", n)
	}
}

// The message stands in the agent's own line behind other work. The end of that work does not mean
// that the message is lost, also when both are read at once.
func TestKilledWhileTheMessageWaits(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	c.say(s, "busy 2")
	c.kill()
	f.journal(s, "K", "once", true)
	f.draft(s, "K", "once")
	f.terminal(s, "send-keys", "Enter")
	time.Sleep(time.Second)
	c = f.start().greet()
	c.ok(c.resume(s))
	c.ok(c.do("session/prompt", with(said(s, "once"), "idempotencyKey", "K")))
	c.say(s, "other")
	c.says("heard: other")
	if n := f.times(s, "once"); n != 1 {
		t.Errorf("the agent was told %d times", n)
	}
}

func TestKilledAtAnyMoment(t *testing.T) {
	for wait := 0; wait <= 700; wait += 70 {
		t.Run(fmt.Sprint(wait), func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			c := f.start().greet()
			s := c.open()
			c.say(s, "first")
			c.idle()
			c.call("session/prompt", with(said(s, "once"), "idempotencyKey", "K"))
			time.Sleep(time.Duration(wait) * time.Millisecond)
			c.kill()
			c = f.start().greet()
			c.ok(c.resume(s))
			c.ok(c.do("session/prompt", with(said(s, "once"), "idempotencyKey", "K")))
			c.say(s, "other")
			c.says("heard: other")
			if n := f.times(s, "once"); n != 1 {
				t.Errorf("the agent was told %d times", n)
			}
			if n := f.launches(s); n != 1 {
				t.Errorf("the agent was started %d times", n)
			}
		})
	}
}

// What a dead owner left in the box cannot be cleared under a person's hands.
func TestATextIsLeftAndAPersonHasTheTerminal(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	c.say(s, "first")
	c.idle()
	c.kill()
	f.journal(s, "K", "once", false)
	f.draft(s, "K", "once")
	leave := f.person(s)
	c = f.start().greet()
	c.ok(c.resume(s))
	p := c.call("session/prompt", with(said(s, "once"), "idempotencyKey", "K"))
	c.update("a notice", func(u update) bool { return u.Update.SessionUpdate == "notice" })
	time.Sleep(6 * time.Second)
	if c.answered(p) || !f.inBox(s, "K") {
		t.Fatal("the terminal was used under the person's hands")
	}
	leave()
	c.ok(c.answer(p))
	c.says("heard: once")
	if n := f.launches(s); n != 1 {
		t.Errorf("the agent was started %d times", n)
	}
}

func TestAResumeIsTakenBack(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	c.say(s, "one")
	c.idle()
	resume := obj{"sessionId": s, "cwd": f.folder}
	takeBack := func(c *client, wait time.Duration) {
		t.Helper()
		id := c.call("session/resume", resume)
		time.Sleep(wait)
		at := time.Now()
		c.notify("$/cancel_request", obj{"requestId": id})
		c.wants(-32800, c.answer(id))
		if took := time.Since(at); took > 3*time.Second {
			t.Errorf("the answer took %v", took)
		}
	}
	// While another process has the session, it waits for that one.
	d := f.start().greet()
	takeBack(d, 500*time.Millisecond)
	d.ok(d.do("session/close", obj{"sessionId": s}))
	c.leave()

	for range 5 { // and with the next request right behind it
		id := d.call("session/resume", resume)
		d.notify("$/cancel_request", obj{"requestId": id})
		shut := d.call("session/close", obj{"sessionId": s})
		again := d.call("session/resume", resume)
		d.wants(-32800, d.answer(id))
		d.ok(d.answer(shut))
		d.ok(d.answer(again))

		shut = d.call("session/close", obj{"sessionId": s})
		again = d.call("session/resume", resume)
		d.notify("$/cancel_request", obj{"requestId": again})
		d.ok(d.answer(shut))
		if m := d.answer(again); m.Error != nil {
			d.wants(-32800, m)
		}
		d.ok(d.do("session/close", obj{"sessionId": s}))

		id = d.call("session/resume", resume)
		d.notify("$/cancel_request", obj{"requestId": id})
		again = d.call("session/resume", resume)
		if m := d.answer(id); m.Error != nil {
			d.wants(-32800, m)
		}
		d.ok(d.answer(again))
		d.say(s, "still here")
		d.idle()
		d.ok(d.do("session/close", obj{"sessionId": s}))
	}
}

// The agent still works when a new client comes and wants it to stop, before it knows more.
func TestCancelWhileItIsOpened(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	c.say(s, "busy 60")
	c.leave()
	c = f.start().greet()
	id := c.call("session/resume", obj{"sessionId": s, "cwd": f.folder})
	c.notify("session/cancel", obj{"sessionId": s})
	c.ok(c.answer(id))
	if how := c.idle(); how != "cancelled" {
		t.Errorf("ended %s", how)
	}
	c.say(s, "on")
	c.says("heard: on")
}

func TestCloseTwice(t *testing.T) {
	c := setup(t).start().greet()
	s := c.open()
	c.say(s, "busy 60")
	a, b := c.call("session/close", obj{"sessionId": s}), c.call("session/close", obj{"sessionId": s})
	c.ok(c.answer(a))
	c.ok(c.answer(b))
	ended, first := -1, -1
	for i, m := range c.all() {
		if u, ok := updateOf(m); ok && u.Update.StopReason == "cancelled" {
			ended = i
		}
		if id := string(m.ID); m.Method == "" && first < 0 && (id == fmt.Sprint(a) || id == fmt.Sprint(b)) {
			first = i
		}
	}
	if ended < 0 || first < ended {
		t.Errorf("the work ended in message %d, and the first answer was %d", ended, first)
	}
}

func TestTheSessionsFolderIsRemoved(t *testing.T) {
	gone := func(f *fixture) {
		f.t.Helper()
		f.eventually("nothing is left", func() bool { return len(f.alive()) == 0 })
	}
	t.Run("and its owner", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		c := f.start().greet()
		c.say(c.open(), "busy 60")
		c.kill()
		os.RemoveAll(f.home)
		gone(f)
	})
	t.Run("under its owner", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		c := f.start().greet()
		s := c.open()
		c.say(s, "one")
		c.idle()
		os.RemoveAll(f.home)
		c.wants(-32603, c.do("session/prompt", said(s, "two")))
		c.leave()
		gone(f)
	})
	t.Run("before the agent did anything", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		c := f.start().greet()
		s := c.open()
		f.agentPid(s)
		os.RemoveAll(f.home)
		c.wants(-32603, c.do("session/prompt", said(s, "one")))
		c.leave()
		gone(f)
	})
	t.Run("and the client leaves at once", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		c := f.start().greet()
		c.open()
		os.RemoveAll(f.home)
		c.leave()
		gone(f)
	})
}

// The client leaves, and one agent is slow to end. Nothing new may begin meanwhile.
func TestNothingBeginsWhileItEnds(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	s := c.open()
	syscall.Kill(f.agentPid(s), syscall.SIGSTOP)
	c.cmd.Process.Signal(syscall.SIGTERM)
	time.Sleep(300 * time.Millisecond)
	fresh, back := c.call("session/new", obj{"cwd": f.folder}), c.call("session/resume", obj{"sessionId": s, "cwd": f.folder})
	c.gone()
	for _, id := range []int{fresh, back} {
		if c.answered(id) {
			c.wants(-32603, c.answer(id))
		}
	}
	time.Sleep(500 * time.Millisecond)
	if left := f.alive(); len(left) > 0 {
		t.Errorf("left behind: %q", left)
	}
}

func TestAFoldersNameIsNotACommand(t *testing.T) {
	f := setup(t)
	c := f.start().greet()
	for _, name := range []string{"C#(touch HACKED)", "##(touch HACKED)#{pid}", "#[bold]x"} {
		f.folder = filepath.Join(f.root, "work", name)
		if err := os.Mkdir(f.folder, 0o700); err != nil {
			t.Fatal(err)
		}
		s := c.open()
		if cwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", f.agentPid(s))); cwd != f.folder {
			t.Errorf("the agent is in %q (%v), not in %q", cwd, err, f.folder)
		}
	}
	time.Sleep(500 * time.Millisecond)
	var ran []string
	filepath.WalkDir(f.root, func(path string, _ os.DirEntry, _ error) error {
		if filepath.Base(path) == "HACKED" {
			ran = append(ran, path)
		}
		return nil
	})
	if slices.Sort(ran); len(ran) > 0 {
		t.Errorf("a command was run: %q", ran)
	}
}
