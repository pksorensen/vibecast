package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// The thread seam sits beside Adapter. Adapter starts a station in an assembly line; a
// ThreadAdapter runs one conversation that sleeps and wakes for weeks. Resume is therefore
// strict, a missing binary is an error, and a message has a receipt.
//
// The rules are in docs/architecture/agent-threads-contract.md in agentics-live/www.

const KindFake Kind = "fake"

var (
	// ErrSessionNotFound: the asked-for conversation does not exist. Never "take the latest".
	ErrSessionNotFound = errors.New("agent session not found")
	// ErrNotNow: nothing was typed; try again later.
	ErrNotNow = errors.New("the agent cannot take a message now")
	// ErrUnsure: something was typed, but not confirmed as sent.
	ErrUnsure = errors.New("the message was typed but not seen sent")
	// ErrNotSent: something was typed, and Enter has not been pressed. It is an ErrUnsure too.
	ErrNotSent = fmt.Errorf("%w: Enter was not pressed", ErrUnsure)
)

// Readiness is what `vibecast agents probe` reports.
type Readiness struct {
	Version string
	Ready   bool
	Reason  string
}

// Model is one a person can choose for an agent. A runner passes it on to the platform unchanged.
type Model struct {
	ID    string `json:"id"` // what ThreadLaunch.Model takes
	Label string `json:"label,omitempty"`
	// Efforts: nil means unknown, empty means that the model has no effort setting. omitzero keeps
	// the two apart; omitempty would not.
	Efforts       []string `json:"efforts,omitzero"`
	DefaultEffort string   `json:"defaultEffort,omitempty"`
}

type ThreadLaunch struct {
	Folder    string
	Dir       string // the wake's own folder, outside the repository
	Hook      string // shell command every hook runs
	HookLimit time.Duration
	Files     string // folder with long messages, which the agent may read
	SessionID string
	Resume    bool
	Model     string
	Effort    string
	Auto      bool // permission policy "auto"; otherwise ask
	Prompt    string
}

type ThreadAdapter interface {
	Kind() Kind
	BinaryName() string
	// Models is what the agent can be asked to use, known without the agent or a network. nil means
	// unknown, empty means that none can be used.
	Models() []Model
	Preflight(ctx context.Context, bin string) (Readiness, error)
	// Plan writes the agent's own configuration into in.Dir and returns the command line.
	Plan(bin string, in ThreadLaunch) ([]string, error)
	// Environ removes what belongs to another session of the agent and adds what a thread needs.
	Environ(env []string) []string
	// NewSessionID is the id a new conversation gets, or "" when the agent names it itself. Such an
	// agent tells the id with its first message, and until then only its screen says that it is ready.
	NewSessionID() string
	// SessionFile is where the conversation is kept, or "" when there is none.
	SessionFile(id string) (string, error)
	// OpenBy returns the pid of a living process that has the session open, or 0.
	OpenBy(id string) int
	// ResumeCommand is what a person types to carry on without vibecast.
	ResumeCommand(id string) string
	// HookRequest returns the request a hook payload asks a person, or nil.
	HookRequest(raw []byte) *Request
	// HookAnswer is what the hook prints to give the agent the answer.
	HookAnswer(raw []byte, a Answer) ([]byte, error)
	Attach(rt Runtime) Session
}

// Session is a running agent. Events are read with a cursor instead of a channel: the reader
// stores the cursor together with what it made of the events, so a restarted worker neither
// loses nor repeats one.
type Session interface {
	Events(after Cursor) ([]Event, Cursor, error)
	// Deliver types a message. before is called at the last moment nothing has been typed, and
	// entering, which may be nil, at the last moment Enter has not been pressed.
	Deliver(ctx context.Context, text string, before, entering func() error) error
	// Nudge sends Enter again when the typed text is still in the input box.
	Nudge() error
	// Withdraw clears text that was typed without Enter. nil means that the box is empty. It says
	// nothing about a message for which Enter was pressed: the screen may be behind.
	Withdraw(ctx context.Context) error
	Interrupt() error
	Answer(requestID string, a Answer) error
	// Blocked names a start-up dialog that only a person can answer, or "".
	Blocked() string
	// Ready says that the input box is there.
	Ready() bool
}

// Runtime is what vibecast started.
type Runtime struct {
	Pane     Pane
	Spool    string
	Requests string
	// Whole also reports the conversation itself from the transcript: what a person said and which
	// tools were used, so that history and live output come from the same rows.
	Whole bool
}

// Pane is the agent's terminal.
type Pane interface {
	Capture() (string, error)
	Paste(text string) error
	Key(name string) error
	// Lock keeps a person from taking the terminal while a message is typed. It fails when
	// somebody already has it.
	Lock() (unlock func(), err error)
}

type Cursor struct {
	Hooks   int64  `json:"hooks"`
	Session string `json:"session"`
	File    string `json:"file,omitempty"`
	Offset  int64  `json:"offset"`
	Turn    string `json:"turn,omitempty"`
	Since   int64  `json:"since,omitempty"` // with Whole: when the terminal came to this conversation, in ns
}

type EventType string

const (
	EventSession     EventType = "session"
	EventSubmitted   EventType = "submitted"
	EventAccepted    EventType = "accepted"
	EventTurn        EventType = "turn" // something happened in TurnID
	EventTurnEnded   EventType = "turn.ended"
	EventText        EventType = "text"
	EventToolStarted EventType = "tool.started"
	EventToolEnded   EventType = "tool.ended"
	EventRequest     EventType = "request"
	EventBackground  EventType = "background"
	EventLogin       EventType = "login"
	EventMessage     EventType = "message" // what the agent was told; only with Runtime.Whole
)

type Event struct {
	Type    EventType
	At      time.Time
	TurnID  string
	Origin  string   // message | terminal | schedule
	Keys    []string // id lines found
	Session string
	Outcome string // completed | failed | interrupted
	Text    string
	Reason  string
	Tool    *Tool
	Request *Request
	Count   int
	ID      string // the row a text or message is in
	Key     string // the id line of a message, when it has one
	Agent   string // a subagent of the agent did this
	Old     bool   // it was in the conversation before the terminal came to it
}

type Tool struct {
	ID, Class, Name, Summary string
	OK                       bool
}

type Request struct {
	ID         string          `json:"id"`
	Kind       string          `json:"kind"` // permission | question
	Title      string          `json:"title"`
	Detail     string          `json:"detail"`
	Options    json.RawMessage `json:"options,omitempty"`
	Generation int             `json:"generation"`
	OpenedAt   time.Time       `json:"openedAt"`
	Hook       Process         `json:"hook"`
	ToolID     string          `json:"toolId,omitempty"` // the tool call that needs permission, when known
	Agent      string          `json:"agent,omitempty"`  // the subagent that asks
	Input      json.RawMessage `json:"input,omitempty"`  // all the tool is asked to do. Detail may leave some of it out
}

// AskInText answers a question when nobody can be shown a form. The agent gets only the reason.
const AskInText = "ask-in-text"

type Answer struct {
	Decision string          `json:"decision,omitempty"` // allow | deny | AskInText
	Reason   string          `json:"reason,omitempty"`
	Answers  json.RawMessage `json:"answers,omitempty"`
}

// NamesItself says that the agent chooses the ids of its conversations.
func NamesItself(a ThreadAdapter) bool { return a.NewSessionID() == "" }

func ThreadFor(kind Kind) (ThreadAdapter, error) {
	for _, a := range ThreadAdapters() {
		if a.Kind() == kind {
			return a, nil
		}
	}
	return nil, fmt.Errorf("agent %q cannot run threads", kind)
}

func ThreadAdapters() []ThreadAdapter {
	return []ThreadAdapter{claudeThread{}, codexThread{}, fakeThread{}}
}

// ── The id line ──────────────────────────────────────────────────────────────
//
// Every message starts with a line naming it. It is the receipt, and it keeps a leading "!" or
// "/" in the message from being read as a command.

const idLineStart = "[thr:"

// IDLine never holds more than one line, or anything but the characters of an id.
func IDLine(key string) string {
	return idLineStart + strings.Map(func(r rune) rune {
		if r < 0x80 && (r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || strings.ContainsRune("._:-", r)) {
			return r
		}
		return -1
	}, key) + "]"
}

// Compose returns the text that is given to the agent. Control characters are removed: an
// escape sequence could end the paste early and turn the rest into keystrokes.
func Compose(key, text string) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			return -1
		}
		return r
	}, text)
	lines := strings.Split(strings.TrimRight(text, "\n "), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, idLineStart) {
			lines[i] = " " + l // must not pass for another message's receipt
		}
	}
	out := IDLine(key) + "\n" + strings.Join(lines, "\n")
	if strings.HasSuffix(out, `\`) {
		out += " " // a last backslash turns Enter into a line break
	}
	return out
}

// FindKeys returns the ids of the messages in a prompt, one per id line.
func FindKeys(prompt string) []string {
	var keys []string
	for _, l := range strings.Split(prompt, "\n") {
		l = strings.TrimRight(l, " \r")
		if strings.HasPrefix(l, idLineStart) && strings.HasSuffix(l, "]") {
			keys = append(keys, l[len(idLineStart):len(l)-1])
		}
	}
	return keys
}

type part struct{ key, text string }

// splitMessage takes a prompt apart at its id lines. An agent may put several queued messages in
// one prompt, and what stands before the first id line was typed by a person.
func splitMessage(prompt string) []part {
	var parts []part
	var lines []string
	key := ""
	add := func() {
		if text := strings.TrimSpace(strings.Join(lines, "\n")); text != "" || key != "" {
			parts = append(parts, part{key, text})
		}
		lines = nil
	}
	for _, l := range strings.Split(prompt, "\n") {
		if keys := FindKeys(l); len(keys) > 0 {
			add()
			key = keys[0]
			continue
		}
		lines = append(lines, l)
	}
	add()
	return parts
}

// ── History ──────────────────────────────────────────────────────────────────

// History reads a conversation's file from an offset up to another, or to its end when upTo is
// negative. It returns the same events as Session.Events with Runtime.Whole, and where it stopped.
func History(a ThreadAdapter, file string, from, upTo int64) ([]Event, int64, error) {
	s, ok := a.Attach(Runtime{Whole: true}).(*terminalSession)
	if !ok {
		return nil, from, fmt.Errorf("%s has no history", a.Kind())
	}
	c := Cursor{File: file, Offset: from}
	rows, err := s.rows(c)
	if err != nil {
		return nil, from, err
	}
	var events []Event
	for _, r := range rows {
		if upTo >= 0 && r.end > upTo {
			break
		}
		events = append(events, s.rowEvents(&c, r)...)
	}
	return events, c.Offset, nil
}

// ── Presence ─────────────────────────────────────────────────────────────────

type Presence int

const (
	Unknown Presence = iota
	Absent
	Present
)

// Lookup says for each key whether the message is part of a conversation. Only for an agent
// that is not running: the file must be complete.
func Lookup(a ThreadAdapter, c Cursor, keys []string) map[string]Presence {
	out := map[string]Presence{}
	s, ok := a.Attach(Runtime{}).(*terminalSession)
	if !ok {
		return out
	}
	path := c.File
	if path == "" {
		var err error
		if path, err = a.SessionFile(c.Session); err != nil {
			return out
		}
		if path == "" { // it never got as far as having a conversation
			for _, k := range keys {
				out[k] = Absent
			}
			return out
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if c.Offset == 0 && os.IsNotExist(err) {
			for _, k := range keys {
				out[k] = Absent
			}
		}
		return out
	}
	torn := len(data) > 0 && data[len(data)-1] != '\n' && !json.Valid(data[strings.LastIndexByte(string(data), '\n')+1:])
	found := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		for _, k := range s.d.row([]byte(line)).keys {
			found[k] = true
		}
	}
	for _, k := range keys {
		switch {
		case found[k]:
			out[k] = Present
		case !torn:
			out[k] = Absent
		}
	}
	return out
}
