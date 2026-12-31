package acp

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pksorensen/vibecast/internal/agent"
	paths "github.com/pksorensen/vibecast/internal/session"
	"github.com/pksorensen/vibecast/internal/thread"
)

// record is session.json. The agent's own transcripts hold the conversation; this only says
// which ones belong to the session.
type record struct {
	SessionID     string         `json:"sessionId"`
	AgentKind     agent.Kind     `json:"agentKind"`
	Folder        string         `json:"folder"`
	Title         string         `json:"title,omitempty"`
	CreatedAt     time.Time      `json:"createdAt"`
	Conversations []conversation `json:"conversations"`
}

// conversation is one of the agent's own. A person who clears or changes the conversation in the
// terminal adds one to the chain.
type conversation struct {
	ID    string `json:"id"` // "" until an agent that names it itself has done so
	File  string `json:"file,omitempty"`
	Since int64  `json:"since,omitempty"` // when the terminal came to it, in ns. What was there before is not ours
	Begun bool   `json:"begun,omitempty"` // it has at least one message, so it must have a transcript
}

func (r *record) last() *conversation { return &r.Conversations[len(r.Conversations)-1] }

func (r *record) begun() bool {
	return slices.ContainsFunc(r.Conversations, func(c conversation) bool { return c.Begun })
}

// launched is gen-N/start.json: where the transcript was when this agent started. An owner that
// takes over a running agent reads up to there as history, and what follows as this agent's work.
type launched struct {
	Conversation int          `json:"conversation"`
	Cursor       agent.Cursor `json:"cursor"`
}

// typed is a line of prompts.jsonl, written before the prompt is typed. A line with Entered comes
// just before Enter is pressed, and one with End says that it did not get into the conversation.
type typed struct {
	ID     string          `json:"id"`
	Blocks json.RawMessage `json:"blocks,omitempty"`
	Gen    string          `json:"gen,omitempty"`
	At     time.Time       `json:"at,omitzero"`

	Entered bool `json:"entered,omitempty"`
	End     bool `json:"end,omitempty"`
}

var lower32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

func hash(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return lower32.EncodeToString(sum[:])
}

// messageID names a prompt. With a client's key it is always the same for that key, so a retry
// finds the first attempt in the transcript, also after a restart.
func messageID(sessionID, key string) string {
	if key != "" {
		return "k" + hash("vibecast-acp", sessionID, key)[:26]
	}
	b := make([]byte, 20)
	_, _ = rand.Read(b)
	return "m" + lower32.EncodeToString(b)[:26]
}

// StateDir is where all sessions are.
func StateDir() string { return filepath.Join(paths.VibecastDir(), "acp") }

// folderName follows from the ids, so a session is found without an index. It has the form of a
// thread id, which `thread hook` insists on.
func folderName(kind agent.Kind, sessionID string) string {
	return "thr_" + hash(string(kind), sessionID)[:20]
}

func readRecord(folder string) (*record, error) {
	var r record
	if err := agent.ReadJSON(filepath.Join(folder, "session.json"), &r); err != nil {
		return nil, err
	}
	if r.SessionID == "" || len(r.Conversations) == 0 {
		return nil, os.ErrNotExist
	}
	return &r, nil
}

func readPrompts(path string) (all []typed) {
	data, _ := os.ReadFile(path)
	for _, line := range strings.Split(string(data), "\n") {
		var t typed
		if json.Unmarshal([]byte(line), &t) == nil && t.ID != "" {
			all = append(all, t)
		}
	}
	return all
}

// lastTyped is the newest prompt, and how far it got.
func lastTyped(all []typed) (last typed) {
	for _, t := range all {
		if t.Entered && t.ID == last.ID {
			last.Entered = true
		} else {
			last = t
		}
	}
	return last
}

// Listed is a session in a list.
type Listed struct {
	SessionID string     `json:"sessionId"`
	AgentKind agent.Kind `json:"agentKind"`
	Folder    string     `json:"folder"`
	Title     string     `json:"title,omitempty"`
	UpdatedAt time.Time  `json:"updatedAt"`
	Running   bool       `json:"running"`
}

// transcript finds a conversation's file.
func transcript(a agent.ThreadAdapter, c *conversation) string {
	if c.File == "" {
		c.File, _ = a.SessionFile(c.ID)
	}
	return c.File
}

// List returns the sessions made here, the newest first. kind and folder limit it when not empty.
func List(state string, kind agent.Kind, folder string) ([]Listed, error) {
	entries, err := os.ReadDir(state)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	out := []Listed{}
	for _, e := range entries {
		r, err := readRecord(filepath.Join(state, e.Name()))
		if err != nil || kind != "" && r.AgentKind != kind || folder != "" && r.Folder != folder {
			continue
		}
		a, err := agent.ThreadFor(r.AgentKind)
		if err != nil {
			continue
		}
		l := Listed{SessionID: r.SessionID, AgentKind: r.AgentKind, Folder: r.Folder, Title: r.Title, UpdatedAt: r.CreatedAt}
		if st, err := os.Stat(transcript(a, r.last())); err == nil {
			if st.ModTime().After(l.UpdatedAt) {
				l.UpdatedAt = st.ModTime()
			}
		} else if r.last().Begun {
			continue // the agent has deleted it, so it cannot be resumed
		}
		if h, err := thread.FindHost(state, e.Name()); err == nil {
			l.Running = h.Running()
		}
		out = append(out, l)
	}
	slices.SortStableFunc(out, func(a, b Listed) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	return out, nil
}

// sweep clears up after owners that were killed, and removes sessions nobody ever used.
func sweep(state string) {
	entries, _ := os.ReadDir(state)
	for _, e := range entries {
		folder := filepath.Join(state, e.Name())
		if _, err := os.Stat(filepath.Join(folder, "tmux")); err == nil {
			if h, err := thread.FindHost(state, e.Name()); err == nil && h.Sweep() {
				log.Printf("cleared up what was left of %s", e.Name())
				h.Release()
			}
			continue
		}
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < 24*time.Hour {
			continue
		}
		r, err := readRecord(folder)
		if err != nil || r.begun() || r.last().ID == "" && wasUsed(folder) || time.Since(r.CreatedAt) < 24*time.Hour {
			continue
		}
		if h, err := thread.FindHost(state, e.Name()); err == nil && h.Sweep() {
			if r, err := readRecord(folder); err == nil && !r.begun() {
				_ = h.Remove()
			}
			h.Release()
		}
	}
}

// wasUsed says whether an agent that names its conversations itself has told a name that nobody has
// written down. Then somebody typed in its terminal, and this folder is the way back to it.
func wasUsed(folder string) bool {
	spools, _ := filepath.Glob(filepath.Join(folder, "gen-*", "hooks.jsonl"))
	return slices.ContainsFunc(spools, func(f string) bool {
		st, err := os.Stat(f)
		return err == nil && st.Size() > 0
	})
}

// sessionsOf reads which conversations an agent that has ended was in, from its hooks.
func sessionsOf(talk agent.Session) (out []conversation) {
	for c := (agent.Cursor{}); ; {
		events, next, err := talk.Events(c)
		for _, e := range events {
			if e.Type == agent.EventSession {
				out = append(out, conversation{ID: e.Session, Since: e.At.UnixNano()})
			}
		}
		if err != nil || next == c {
			return out
		}
		c = next
	}
}

// follow adds the conversations that came after the last known one. The owner may have died before it
// wrote them down.
func (r *record) follow(seen []conversation) (changed bool) {
	known := r.last().Since
	for _, c := range seen {
		if c.Since <= known {
			continue
		}
		if last := r.last(); last.ID == "" {
			last.ID, last.Since = c.ID, c.Since
		} else if last.ID != c.ID {
			r.Conversations = append(r.Conversations, c)
		} else {
			continue
		}
		changed = true
	}
	return changed
}

// AttachCommand opens a session's terminal. It is for a person to copy.
func AttachCommand(sessionID string) string {
	name := "vibecast"
	self, _ := os.Executable()
	if found, err := exec.LookPath(name); err != nil || !sameFolder(found, self) {
		name = quote(self)
	}
	if home := os.Getenv("VIBECAST_HOME"); home != "" {
		name = "VIBECAST_HOME=" + quote(home) + " " + name
	}
	return name + " acp attach " + sessionID
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Attach opens the terminal of a session, or says how to go on without one.
func Attach(state, sessionID string, out io.Writer) error {
	for _, a := range agent.ThreadAdapters() {
		name := folderName(a.Kind(), sessionID)
		r, err := readRecord(filepath.Join(state, name))
		if err != nil {
			continue
		}
		h, err := thread.FindHost(state, name)
		if err != nil {
			return err
		}
		if err := h.Attach(); !errors.Is(err, thread.ErrNoAgent) {
			return err
		}
		if !r.last().Begun {
			return fmt.Errorf("no agent runs in session %s, and it has no messages yet", sessionID)
		}
		fmt.Fprintf(out, "No agent runs in this session. Carry on by hand with:\n\n  cd %s && %s\n\nEnd it there before the client sends the next message.\n",
			quote(r.Folder), a.ResumeCommand(r.last().ID))
		return nil
	}
	return fmt.Errorf("there is no session %q", sessionID)
}
