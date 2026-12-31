package acp

import (
	"encoding/json"

	"github.com/pksorensen/vibecast/internal/agent"
)

type entryKind string

const (
	userEntry  entryKind = "user"
	agentEntry entryKind = "agent"
	toolEntry  entryKind = "tool"
)

type toolStatus string

const (
	toolRunning   toolStatus = "running"
	toolCompleted toolStatus = "completed"
	toolFailed    toolStatus = "failed"
	toolCancelled toolStatus = "cancelled"
)

// entry is something the client sees in the conversation.
type entry struct {
	Kind   entryKind
	ID     string
	Text   string
	Blocks json.RawMessage // what the client sent, when it did
	Tool   agent.Tool
	Status toolStatus

	own        bool // known from a request for permission only, and named by us
	background bool // work of a subagent, which goes on when the turn ends
}

func (e *entry) open() bool { return e.Kind == toolEntry && e.Status == toolRunning }

// timeline is the session's conversation as the client knows it. Live updates and replay both
// come from it, so they cannot disagree.
type timeline struct {
	entries []*entry
	index   map[string]*entry
}

func (t *timeline) get(k entryKind, id string) *entry { return t.index[string(k)+"/"+id] }

// add returns nil when the entry is there already.
func (t *timeline) add(e *entry) *entry {
	key := string(e.Kind) + "/" + e.ID
	if t.index[key] != nil {
		return nil
	}
	if t.index == nil {
		t.index = map[string]*entry{}
	}
	t.index[key] = e
	t.entries = append(t.entries, e)
	return e
}

// apply takes in what the agent did, and returns the entry that is new or has changed.
// An open tool is one whose end has not been seen; a final status never changes.
func (t *timeline) apply(e agent.Event, blocks map[string]json.RawMessage) *entry {
	switch e.Type {
	case agent.EventMessage:
		if e.Key != "" {
			return t.add(&entry{Kind: userEntry, ID: e.Key, Text: e.Text, Blocks: blocks[e.Key]})
		}
		return t.add(&entry{Kind: userEntry, ID: e.ID, Text: e.Text})
	case agent.EventText:
		return t.add(&entry{Kind: agentEntry, ID: e.ID, Text: e.Text})
	case agent.EventToolStarted:
		if e.Agent != "" || e.Tool.ID == "" {
			return nil // a subagent's own steps
		}
		return t.add(&entry{Kind: toolEntry, ID: e.Tool.ID, Tool: *e.Tool, Status: toolRunning})
	case agent.EventToolEnded:
		status := toolCompleted
		if !e.Tool.OK {
			status = toolFailed
		}
		if had := t.get(toolEntry, e.Tool.ID); had != nil {
			if !had.open() {
				return nil
			}
			had.Status = status
			return had
		}
		if e.Agent != "" || e.Tool.ID == "" || e.Tool.Name == "" {
			return nil
		}
		return t.add(&entry{Kind: toolEntry, ID: e.Tool.ID, Tool: *e.Tool, Status: status})
	}
	return nil
}

// closeTools gives tools that nobody will finish their last status, and returns them.
func (t *timeline) closeTools(status toolStatus, all bool) (closed []*entry) {
	for _, e := range t.entries {
		if e.open() && (all || !e.background) {
			e.Status = status
			closed = append(closed, e)
		}
	}
	return closed
}

// toolFor finds the call a request is about when the agent does not say it.
func (t *timeline) toolFor(name, summary string) *entry {
	for i := len(t.entries) - 1; i >= 0; i-- {
		if e := t.entries[i]; e.open() && e.Tool.Name == name && e.Tool.Summary == summary {
			return e
		}
	}
	return nil
}

func (t *timeline) title() string {
	for _, e := range t.entries {
		if e.Kind == userEntry {
			if s := firstLine(e.Text, 80); s != "" {
				return s
			}
		}
	}
	return ""
}
