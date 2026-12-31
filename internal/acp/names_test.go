package acp

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/pksorensen/vibecast/internal/agent"
)

// An agent that names its conversations itself says nothing before the first message. The whole
// suite runs with one when VIBECAST_TEST_NAMES_ITSELF is set; these are about the name.

func TestTheAgentNamesItsConversation(t *testing.T) {
	f := setup(t)
	f.namesItself()
	c := f.start().greet()
	s := c.open()
	if got := f.conversation(s); got != "" {
		t.Errorf("a name before the first message: %q", got)
	}
	c.say(s, "one")
	c.says("heard: one")
	c.idle()
	first := f.conversation(s)
	if first == "" || first == s {
		t.Errorf("the conversation is called %q", first)
	}
	c.leave()

	d := f.start().greet()
	d.ok(d.resume(s))
	d.say(s, "recall")
	d.says("you said: one; recall")
	d.idle()
	if got := f.conversation(s); got != first {
		t.Errorf("after a resume it is %q, not %q", got, first)
	}
	f.types(s, "/new")
	d.say(s, "recall")
	d.says("you said: recall")

	if got := f.conversation(s); got == first {
		t.Error("the conversation from the terminal was not taken up")
	}
}

// Nobody has said anything, so the next agent makes a conversation of its own.
func TestResumeBeforeTheFirstMessage(t *testing.T) {
	f := setup(t)
	f.namesItself()
	c := f.start().greet()
	s := c.open()
	c.leave()
	d := f.start().greet()
	d.ok(d.resume(s))
	d.say(s, "one")
	d.says("heard: one")
	d.idle()
}

// The owner dies after the agent has got its first message, and before the name is written down.
func TestTheNameIsFoundAfterADeath(t *testing.T) {
	for _, agentToo := range []bool{false, true} {
		f := setup(t)
		f.namesItself()
		c := f.start().greet()
		s := c.open()
		c.say(s, "one")
		c.says("heard: one")
		c.idle()
		name := f.conversation(s)
		c.cmd.Process.Kill()
		<-c.exited

		path := filepath.Join(f.sessionDir(s), "session.json")
		r, err := readRecord(f.sessionDir(s))
		if err != nil {
			t.Fatal(err)
		}
		r.Conversations = []conversation{{}}
		if err := agent.WriteJSON(path, r); err != nil {
			t.Fatal(err)
		}
		if agentToo {
			f.terminal(s, "kill-server")
			f.eventually("the agent is gone", func() bool { return !agent.FindProcess(f.agentPid(s)).Alive() })
		}

		d := f.start().greet()
		d.ok(d.resume(s))
		if got := f.conversation(s); got != name {
			t.Errorf("agent gone %t: the conversation is %q, not %q", agentToo, got, name)
		}
		d.say(s, "recall")
		d.says("you said: one; recall")
		if n := f.times(s, "one"); n != 1 {
			t.Errorf("the message is there %d times", n)
		}
	}
}

// Codex does not say which call a subagent's request is about, and tells nothing of how it went.
func TestASubagentsCallThatNobodyNames(t *testing.T) {
	f := setup(t)
	f.namesItself()
	c := f.start().greet()
	s := c.open()
	for _, want := range []struct{ option, status string }{{"allow-once", "completed"}, {"reject-once", "failed"}} {
		c.say(s, "helper touch proof")
		c.idle()
		id, _ := c.request("session/request_permission")
		c.permit(id, want.option)
		c.update("the tool ends as "+want.status, func(u update) bool { return u.Update.Status == want.status })
	}
}

// Somebody went on in a new conversation after the owner had died, and then the agent ended too.
func TestANewConversationThatNobodyWroteDown(t *testing.T) {
	f := setup(t)
	f.namesItself()
	c := f.start().greet()
	s := c.open()
	c.say(s, "one")
	c.idle()
	before, err := readRecord(f.sessionDir(s))
	if err != nil {
		t.Fatal(err)
	}
	f.types(s, "/new")
	c.changed(s, "two")
	c.says("heard: two")
	c.idle()
	name := f.conversation(s)
	c.cmd.Process.Kill()
	<-c.exited
	if err := agent.WriteJSON(filepath.Join(f.sessionDir(s), "session.json"), before); err != nil {
		t.Fatal(err)
	}
	f.terminal(s, "kill-server")
	f.eventually("the agent is gone", func() bool { return !agent.FindProcess(f.agentPid(s)).Alive() })

	d := f.start().greet()
	d.ok(d.resume(s))
	if got := f.conversation(s); got != name {
		t.Errorf("the conversation is %q, not %q", got, name)
	}
	if got := strings.Join(d.conversation(0, s), "\n"); !strings.Contains(got, "one") || !strings.Contains(got, "two") {
		t.Errorf("replayed %s", got)
	}
	d.say(s, "recall")
	d.says("you said: two; recall")
}
