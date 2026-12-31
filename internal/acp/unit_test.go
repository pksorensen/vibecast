package acp

import (
	"encoding/json"
	"regexp"
	"slices"
	"testing"

	"github.com/pksorensen/vibecast/internal/agent"
)

func TestMessageID(t *testing.T) {
	a := messageID("s", "key")
	if a != messageID("s", "key") || a == messageID("s", "kez") || a == messageID("t", "key") || a == messageID("sk", "ey") {
		t.Error("an id follows from the session and the key, and from both")
	}
	if messageID("s", "") == messageID("s", "") {
		t.Error("without a key every prompt is a new one")
	}
	// The agent's transcript must give the same id back.
	for _, id := range []string{a, messageID("s", ""), messageID("s", "æ\n]")} {
		if got := agent.FindKeys(agent.Compose(id, "text")); !slices.Equal(got, []string{id}) {
			t.Errorf("%s became %v", id, got)
		}
	}
	if name := folderName("fake", "x"); !regexp.MustCompile(`^thr_[a-z0-9]{20}$`).MatchString(name) || name == folderName("other", "x") {
		t.Errorf("folder %s", name)
	}
}

func TestIDKey(t *testing.T) {
	same := [][2]string{{`1`, `1.0`}, {`1000`, `1e3`}, {`"a"`, `"\u0061"`}}
	for _, x := range same {
		a, ok := idKey(json.RawMessage(x[0]))
		if b, ok2 := idKey(json.RawMessage(x[1])); !ok || !ok2 || a != b {
			t.Errorf("%s and %s: %s %s", x[0], x[1], a, b)
		}
	}
	if a, _ := idKey(json.RawMessage(`1`)); a == `"1"` {
		t.Error("1 is not \"1\"")
	}
	for _, bad := range []string{``, `null`, `true`, `1.5`, `[]`, `{}`} {
		if _, ok := idKey(json.RawMessage(bad)); ok {
			t.Errorf("%s is no id", bad)
		}
	}
}

func TestTypedText(t *testing.T) {
	got, err := typedText(json.RawMessage(`[{"type":"text","text":"a\nb"},{"type":"resource_link","name":"n","uri":"file:///x"},{"type":"text","text":""}]`))
	if err != nil || got != "a\nb\n[n](file:///x)\n" {
		t.Errorf("%q %v", got, err)
	}
	for _, bad := range []string{``, `null`, `{}`, `[]`, `["x"]`, `[{}]`, `[{"type":"text","text":5}]`, `[{"type":"resource_link","uri":"x"}]`, `[{"type":"audio"}]`} {
		if _, err := typedText(json.RawMessage(bad)); err == nil || err.Code != codeBadParams {
			t.Errorf("%s was accepted", bad)
		}
	}
}

func TestTimeline(t *testing.T) {
	tl := timeline{}
	add := func(e agent.Event) *entry {
		return tl.apply(e, map[string]json.RawMessage{"k": json.RawMessage(`[1]`)})
	}
	tool := func(kind, id string, ok bool) agent.Event {
		return agent.Event{Type: agent.EventType(kind), Tool: &agent.Tool{ID: id, Name: "shell", OK: ok}}
	}
	if e := add(agent.Event{Type: agent.EventMessage, ID: "row", Key: "k", Text: "hi"}); e == nil || e.ID != "k" || string(e.Blocks) != "[1]" {
		t.Errorf("message %+v", e)
	}
	if add(agent.Event{Type: agent.EventMessage, ID: "row", Key: "k", Text: "hi"}) != nil {
		t.Error("the same message came twice")
	}
	started, ended := string(agent.EventToolStarted), string(agent.EventToolEnded)
	add(tool(started, "a", false))
	if add(tool(started, "a", false)) != nil { // the hook and the transcript both tell of it
		t.Error("the same tool came twice")
	}
	if e := add(tool(ended, "a", true)); e == nil || e.Status != toolCompleted {
		t.Errorf("ended %+v", e)
	}
	if add(tool(ended, "a", false)) != nil || tl.get(toolEntry, "a").Status != toolCompleted {
		t.Error("a final status changed")
	}
	sub := tool(started, "b", false)
	sub.Agent = "helper"
	if add(sub) != nil {
		t.Error("a subagent's own steps are not shown")
	}
	add(tool(started, "c", false))
	tl.add(&entry{Kind: toolEntry, ID: "d", Status: toolRunning, background: true})
	if got := tl.closeTools(toolCancelled, false); len(got) != 1 || got[0].ID != "c" {
		t.Errorf("closed %v", got)
	}
	if got := tl.closeTools(toolCancelled, true); len(got) != 1 || got[0].ID != "d" {
		t.Errorf("closed %v", got)
	}
}

// An owner that comes back reads the end of one turn and the submit of a waiting message at once,
// before the message has got into the conversation.
func TestTheEndOfAnotherTurn(t *testing.T) {
	s := newSession(&hub{}, "s")
	s.phase, s.typed = awake, &prompt{id: "K", sent: true}
	s.on(agent.Event{Type: agent.EventTurn, TurnID: "a"})
	s.on(agent.Event{Type: agent.EventTurnEnded, TurnID: "a", Outcome: "completed"})
	s.on(agent.Event{Type: agent.EventSubmitted, Keys: []string{"K"}})
	s.finish()
	if s.typed == nil {
		t.Error("the message was given up")
	}
}

func TestARecordFollowsTheTerminal(t *testing.T) {
	r := record{Conversations: []conversation{{ID: "a", Since: 10}}}
	seen := []conversation{{ID: "a", Since: 10}, {ID: "b", Since: 20}, {ID: "a", Since: 30}}
	if !r.follow(seen) || len(r.Conversations) != 3 || r.last().ID != "a" || r.last().Since != 30 {
		t.Errorf("%+v", r.Conversations)
	}
	if r.follow(seen) {
		t.Errorf("twice: %+v", r.Conversations)
	}
	n := record{Conversations: []conversation{{}}}
	if !n.follow(seen[:2]) || len(n.Conversations) != 2 || n.Conversations[0].ID != "a" {
		t.Errorf("%+v", n.Conversations)
	}
}
