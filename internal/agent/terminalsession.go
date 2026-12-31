package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// terminalSession drives an agent that only has hooks, a transcript file and a screen. What
// differs between such agents is the dialect.
type terminalSession struct {
	rt   Runtime
	d    dialect
	said string // the last text read from the transcript
}

type dialect interface {
	// hook turns a payload into events. finalText is set when the payload ends a turn and
	// repeats what the agent said last.
	hook(raw []byte) (events []Event, transcript string, finalText string)
	row(line []byte) row
	screen(capture string) screen
}

// row is what one transcript line tells.
type row struct {
	time   time.Time
	turn   string
	origin string
	keys   []string // messages that are part of the conversation. Queued ones are not
	text   string
	id     string
	prompt string // what a person or vibecast said
	began  []Tool
	ended  []Tool // ID and OK, and the rest when the row has it

	outcome string // the turn has ended, for an agent that says it here and not with a hook
	reason  string
	login   bool // and that was because the sign-in is gone
}

type screen struct {
	input   bool   // the box is there and takes text
	draft   string // what is in it
	blocked string // start-up dialog
}

const (
	hookPageMax  = 200
	transcriptAt = 1500 * time.Millisecond // how long the transcript may trail the hook that ends a turn
)

type transcriptRow struct {
	at  time.Time
	end int64
	row
}

type hookRow struct {
	end        int64
	rec        spoolRecord
	events     []Event
	transcript string
	final      string
}

// Events merges the transcript and the hooks by time. The transcript is read first: whatever a
// hook reported before a row was written is then in the spool too.
func (s *terminalSession) Events(after Cursor) ([]Event, Cursor, error) {
	c := after
	rows, err := s.rows(c)
	if err != nil {
		return nil, after, err
	}
	hooks, err := s.hooks(c)
	if err != nil {
		return nil, after, err
	}
	var events []Event
	take := func(until time.Time) {
		for len(rows) > 0 && (until.IsZero() || rows[0].at.Before(until)) {
			events = append(events, s.rowEvents(&c, rows[0])...)
			rows = rows[1:]
		}
	}
	for _, h := range hooks {
		if h.rec.At.IsZero() { // torn
			c.Hooks = h.end
			continue
		}
		take(h.rec.At)
		if h.final != "" && h.final != s.said && time.Since(h.rec.At) < transcriptAt {
			return events, c, nil // the last words come first
		}
		for _, e := range h.events {
			e.At = h.rec.At
			if e.Type == EventSession {
				if e.Session != c.Session && c.File != "" {
					take(time.Time{})
					c.File, c.Offset, c.Turn = "", 0, ""
				}
				if s.rt.Whole && e.Session != c.Session {
					c.Since = h.rec.At.UnixNano()
				}
				c.Session = e.Session
			}
			events = append(events, e)
		}
		found := c.File == "" && h.transcript != ""
		if c.File == "" {
			c.File = h.transcript
		}
		if h.rec.Request != nil {
			events = append(events, Event{Type: EventRequest, At: h.rec.At, Request: h.rec.Request})
		}
		c.Hooks = h.end
		if s.rt.Whole && found {
			return events, c, nil // the transcript's rows belong between the next hooks
		}
	}
	if len(hooks) < hookPageMax {
		take(time.Time{})
	}
	return events, c, nil
}

func (s *terminalSession) hooks(c Cursor) ([]hookRow, error) {
	var out []hookRow
	err := eachLine(s.rt.Spool, c.Hooks, func(line []byte, end int64) bool {
		h := hookRow{end: end}
		if json.Unmarshal(line, &h.rec) == nil {
			h.events, h.transcript, h.final = s.d.hook(h.rec.Raw)
		}
		out = append(out, h)
		return len(out) < hookPageMax
	})
	return out, err
}

func (s *terminalSession) rows(c Cursor) ([]transcriptRow, error) {
	if c.File == "" {
		return nil, nil
	}
	var out []transcriptRow
	var last time.Time
	err := eachLine(c.File, c.Offset, func(line []byte, end int64) bool {
		r := transcriptRow{end: end, row: s.d.row(line)}
		if r.time.After(last) {
			last = r.time
		}
		r.at = last
		out = append(out, r)
		return true
	})
	return out, err
}

func (s *terminalSession) rowEvents(c *Cursor, r transcriptRow) []Event {
	var out []Event
	c.Offset = r.end
	if r.turn != "" {
		if r.turn != c.Turn {
			out = append(out, Event{Type: EventTurn, At: r.at, TurnID: r.turn, Origin: r.origin})
		}
		c.Turn = r.turn
	}
	if len(r.keys) > 0 {
		out = append(out, Event{Type: EventAccepted, At: r.at, TurnID: c.Turn, Keys: r.keys})
	}
	id := r.id
	if id == "" {
		id = fmt.Sprintf("row%d", r.end)
	}
	if s.rt.Whole {
		for i, p := range splitMessage(r.prompt) {
			e := Event{Type: EventMessage, At: r.at, TurnID: c.Turn, ID: id, Key: p.key, Text: p.text}
			if i > 0 && p.key == "" {
				e.ID = fmt.Sprintf("%s.%d", id, i)
			}
			out = append(out, e)
		}
	}
	if r.text != "" {
		s.said = r.text
		out = append(out, Event{Type: EventText, At: r.at, TurnID: c.Turn, Text: r.text, ID: id})
	}
	if s.rt.Whole {
		for i := range r.began {
			out = append(out, Event{Type: EventToolStarted, At: r.at, TurnID: c.Turn, Tool: &r.began[i]})
		}
		for i := range r.ended {
			out = append(out, Event{Type: EventToolEnded, At: r.at, TurnID: c.Turn, Tool: &r.ended[i]})
		}
	}
	if r.outcome != "" {
		out = append(out, Event{Type: EventTurnEnded, At: r.at, TurnID: c.Turn, Outcome: r.outcome, Reason: r.reason})
		if r.login {
			out = append(out, Event{Type: EventLogin, At: r.at, Reason: "the agent's sign-in was refused"})
		}
	}
	if s.rt.Whole {
		if c.Since > 0 && !r.at.IsZero() && r.at.UnixNano() < c.Since {
			for i := range out {
				out[i].Old = true
			}
		}
	}
	return out
}

// eachLine calls f with every complete line from an offset on. A line without its end is not
// written yet, or torn.
func eachLine(path string, from int64, f func(line []byte, end int64) bool) error {
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Seek(from, io.SeekStart); err != nil {
		return err
	}
	r := bufio.NewReaderSize(file, 64*1024)
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		from += int64(len(line))
		if !f(line, from) {
			return nil
		}
	}
}

func (s *terminalSession) look() (screen, error) {
	c, err := s.rt.Pane.Capture()
	if err != nil {
		return screen{}, err
	}
	return s.d.screen(c), nil
}

func (s *terminalSession) Deliver(ctx context.Context, text string, before, entering func() error) error {
	unlock, err := s.rt.Pane.Lock()
	if err != nil {
		return ErrNotNow
	}
	defer unlock()
	if err := s.emptyBox(ctx); err != nil {
		return err
	}
	if err := before(); err != nil {
		return err
	}
	if err := s.rt.Pane.Paste(text); err != nil {
		return fmt.Errorf("%w: %v", ErrUnsure, err)
	}
	// Enter is only sent when the text is seen in the box, so it can never answer a dialog.
	last := ""
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		if !pause(ctx, 120*time.Millisecond) {
			return ErrNotSent
		}
		now, err := s.look()
		if err == nil && now.input && now.draft != "" && now.draft == last {
			if entering != nil {
				if err := entering(); err != nil {
					return fmt.Errorf("%w: %v", ErrNotSent, err)
				}
				entering = nil
				// That took time, and a dialog may have opened meanwhile.
				if again, err := s.look(); err != nil || !again.input || again.draft != now.draft {
					last = ""
					continue
				}
			}
			if err := s.rt.Pane.Key("Enter"); err != nil {
				return fmt.Errorf("%w: %v", ErrUnsure, err)
			}
			return nil
		}
		last = now.draft
	}
	return ErrNotSent
}

// emptyBox clears what an earlier delivery, or a person who left, has typed and not sent.
func (s *terminalSession) emptyBox(ctx context.Context) error {
	for i := 0; i < 40; i++ {
		now, err := s.look()
		if err != nil || !now.input {
			return ErrNotNow
		}
		if now.draft == "" {
			return nil
		}
		if s.rt.Pane.Key("C-u") != nil || !pause(ctx, 80*time.Millisecond) {
			return ErrNotNow
		}
	}
	return ErrNotNow
}

func (s *terminalSession) Withdraw(ctx context.Context) error {
	unlock, err := s.rt.Pane.Lock()
	if err != nil {
		return ErrNotNow
	}
	defer unlock()
	if err := s.emptyBox(ctx); err != nil {
		return err
	}
	pause(ctx, 300*time.Millisecond) // a slow terminal may only now show what was pasted
	return s.emptyBox(ctx)
}

func (s *terminalSession) Nudge() error {
	unlock, err := s.rt.Pane.Lock()
	if err != nil {
		return ErrNotNow
	}
	defer unlock()
	if now, err := s.look(); err != nil || !now.input || now.draft == "" {
		return ErrNotNow
	}
	return s.rt.Pane.Key("Enter")
}

func (s *terminalSession) Interrupt() error {
	unlock, err := s.rt.Pane.Lock()
	if err != nil {
		return ErrNotNow
	}
	defer unlock()
	return s.rt.Pane.Key("Escape")
}

func (s *terminalSession) Answer(id string, a Answer) error {
	return giveAnswer(s.rt.Requests, id, a)
}

func (s *terminalSession) Blocked() string {
	now, err := s.look()
	if err != nil {
		return ""
	}
	return now.blocked
}

func (s *terminalSession) Ready() bool {
	now, err := s.look()
	return err == nil && now.input
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// clip shortens text for a title or summary. Longer fields are cut where events are written.
func clip(s string, max int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func compactJSON(raw json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return string(raw)
	}
	return b.String()
}
