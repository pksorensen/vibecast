package thread

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/pksorensen/vibecast/internal/agent"
)

// state is everything a new worker needs to go on where a killed one stopped.
type state struct {
	HostSeq    int                 `json:"hostSeq"`
	Cursor     agent.Cursor        `json:"cursor"`
	SessionID  string              `json:"sessionId"`
	Resumed    bool                `json:"resumed"`
	Version    string              `json:"version"`
	Launched   bool                `json:"launched"`
	Ready      bool                `json:"ready"`
	AwakeSince time.Time           `json:"awakeSince"`
	Turn       string              `json:"turn,omitempty"`
	Ended      []string            `json:"ended,omitempty"` // turns that must not start again
	LastTurn   time.Time           `json:"lastTurn"`
	Background int                 `json:"background,omitempty"`
	Held       bool                `json:"held,omitempty"`
	Requests   []string            `json:"requests,omitempty"` // open
	Items      map[string]*handled `json:"items"`
	Stopping   string              `json:"stopping,omitempty"` // why the worker ended the agent
	Exit       *int                `json:"exit,omitempty"`     // exit code of `thread run`
}

// handled is an inbox item this thread has dealt with. The server repeats items until it has the
// receipt, and a receipt can be lost with its generation.
type handled struct {
	Kind   string    `json:"kind"`
	ID     string    `json:"id"`
	Phase  phase     `json:"phase"`
	At     time.Time `json:"at"`
	Result string    `json:"result,omitempty"`
	Reason string    `json:"reason,omitempty"`
	Nudged bool      `json:"nudged,omitempty"`
	Old    bool      `json:"old,omitempty"` // from an earlier generation; tell the server again
}

type phase string

const (
	typing    phase = "typing"    // handed to the agent, no sign of it yet
	submitted phase = "submitted" // the agent has it; not yet in the conversation
	uncertain phase = "uncertain"
	done      phase = "done"
)

// journal is the only place events get a number. One line is one step: the events and the state
// after them. So a step has either happened or not.
type journal struct {
	path  string
	saved []byte
	size  int64
	out   *outbox
}

// journalMax is when a journal starts over with only the state. A wake can last for days.
var journalMax int64 = 16 << 20

type journalLine struct {
	State  json.RawMessage `json:"state,omitempty"`
	Events []wireEvent     `json:"events,omitempty"`
}

func openJournal(dir string, generation int, c *client) (*journal, *state, error) {
	j := &journal{path: filepath.Join(dir, "journal.jsonl"), out: newOutbox(dir, generation, c)}
	st := &state{Items: map[string]*handled{}}
	f, err := os.Open(j.path)
	if os.IsNotExist(err) {
		return j, st, nil
	} else if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil {
		j.size = info.Size()
	}
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			break
		}
		var l journalLine
		if json.Unmarshal(line, &l) != nil {
			continue
		}
		if l.State != nil {
			j.saved = l.State
		}
		j.out.add(l.Events)
	}
	if j.saved != nil {
		if err := json.Unmarshal(j.saved, st); err != nil {
			return nil, nil, err
		}
	}
	return j, st, nil
}

func (j *journal) write(st *state, events []wireEvent) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if len(events) == 0 && bytes.Equal(b, j.saved) {
		return nil
	}
	line, err := json.Marshal(journalLine{State: b, Events: events})
	if err != nil {
		return err
	}
	if j.size > journalMax && j.out.empty() { // the server has every event so far
		j.size = 0
		err = agent.WriteFile(j.path, append(line, '\n'))
	} else {
		err = agent.AppendLine(j.path, line)
	}
	if err != nil {
		return err
	}
	j.size += int64(len(line)) + 1
	j.saved = b
	j.out.add(events)
	return nil
}

const textMax = 32 * 1024

// bound cuts long text on a character boundary.
func bound(data map[string]any) map[string]any {
	for k, v := range data {
		if s, ok := v.(string); ok && len(s) > textMax {
			s = s[:textMax]
			for r, n := utf8.DecodeLastRuneInString(s); r == utf8.RuneError && n == 1; r, n = utf8.DecodeLastRuneInString(s) {
				s = s[:len(s)-1]
			}
			data[k], data["truncated"] = s, true
		}
	}
	return data
}

// ── Upload ───────────────────────────────────────────────────────────────────

// outbox sends events in order until the server has them.
type outbox struct {
	generation int
	c          *client
	file       string

	mu      sync.Mutex
	pending []wireEvent
	acked   int
	refused bool // an earlier wake's events that the server no longer takes
	wake    chan struct{}
}

func newOutbox(dir string, generation int, c *client) *outbox {
	o := &outbox{generation: generation, c: c, file: filepath.Join(dir, "acked"), wake: make(chan struct{}, 1)}
	b, _ := os.ReadFile(o.file)
	o.acked, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	return o
}

func (o *outbox) add(events []wireEvent) {
	o.mu.Lock()
	for _, e := range events {
		if e.HostSeq > o.acked {
			o.pending = append(o.pending, e)
		}
	}
	o.mu.Unlock()
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

func (o *outbox) empty() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.pending) == 0 || o.refused
}

func (o *outbox) next() []wireEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	size := 0
	for i, e := range o.pending {
		b, _ := json.Marshal(e)
		if size += len(b); i > 0 && (size > 512*1024 || i == 100) {
			return append([]wireEvent(nil), o.pending[:i]...)
		}
	}
	return append([]wireEvent(nil), o.pending...)
}

// run uploads until ctx ends. With once set it returns when nothing is left.
func (o *outbox) run(ctx context.Context, once bool) {
	delay := 250 * time.Millisecond
	for {
		batch := o.next()
		if len(batch) == 0 {
			if once {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-o.wake:
				continue
			}
		}
		acked, err := o.c.events(ctx, o.generation, batch)
		var s *statusError
		if errors.As(err, &s) && (s.code == 400 || s.code == 413 || s.code == 422) {
			// The server will never take these. Holding on to them would hold everything behind
			// them, so one goes without its content.
			if len(batch) > 1 {
				acked, err = o.c.events(ctx, o.generation, batch[:1])
			}
			if errors.As(err, &s) && (s.code == 400 || s.code == 413 || s.code == 422) {
				log.Printf("event %d (%s) was refused and is sent without content: %v", batch[0].HostSeq, batch[0].Type, err)
				batch[0].Data = map[string]any{"truncated": true}
				acked, err = o.c.events(ctx, o.generation, batch[:1])
			}
		}
		if err == nil && acked >= batch[0].HostSeq {
			o.mark(acked)
			delay = 250 * time.Millisecond
			continue
		}
		if once && errors.As(err, &s) && (s.code == 401 || s.code == 409) {
			log.Printf("the events of generation %d are no longer wanted: %v", o.generation, err)
			o.mu.Lock()
			o.refused = true
			o.mu.Unlock()
			return
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("events not delivered, will retry: %v", err)
		}
		if err == nil && acked < batch[0].HostSeq-1 {
			o.rewind(acked)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, 15*time.Second)
	}
}

func (o *outbox) mark(acked int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.acked = acked
	for len(o.pending) > 0 && o.pending[0].HostSeq <= acked {
		o.pending = o.pending[1:]
	}
	// Losing this file only means that events are sent again.
	_ = os.WriteFile(o.file, []byte(strconv.Itoa(acked)), 0o600)
}

// rewind reads events again that the server has lost, for instance when it was restored from a
// backup.
func (o *outbox) rewind(acked int) {
	var all []wireEvent
	b, err := os.ReadFile(filepath.Join(filepath.Dir(o.file), "journal.jsonl"))
	if err != nil {
		return
	}
	for _, line := range bytes.Split(b, []byte("\n")) {
		var l journalLine
		if json.Unmarshal(line, &l) == nil {
			all = append(all, l.Events...)
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.acked, o.pending = acked, nil
	for _, e := range all {
		if e.HostSeq > acked {
			o.pending = append(o.pending, e)
		}
	}
}
