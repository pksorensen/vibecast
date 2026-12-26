package thread

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"regexp"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/pksorensen/vibecast/internal/agent"
)

func (w *worker) pollInbox(ctx context.Context, out chan<- []inboxItem) {
	delay := time.Second
	seen := map[string]bool{}
	for {
		items, err := w.c.inbox(ctx, w.spec.Generation, 25)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("inbox: %v", err)
			if !sleepCtx(ctx, delay) {
				return
			}
			delay = min(delay*2, 15*time.Second)
			continue
		}
		delay = time.Second
		fresh := false
		for _, it := range items {
			fresh = fresh || !seen[itemKey(it)]
			seen[itemKey(it)] = true
		}
		if len(items) > 0 {
			select {
			case out <- items:
			case <-ctx.Done():
				return
			}
		}
		// The server answers at once as long as an item has no receipt.
		pause := 50 * time.Millisecond
		if len(items) > 0 && !fresh {
			pause = time.Second
		}
		if !sleepCtx(ctx, pause) {
			return
		}
	}
}

// itemKey names an item in the state, and in the agent's conversation. A message id cannot hold
// a dot, so the kinds never mix.
func itemKey(it inboxItem) string {
	switch {
	case it.Kind == "answer":
		return "answer." + answerRequest(it)
	case it.Kind != "message":
		return "command." + it.ItemID
	case it.Resends > 0:
		return fmt.Sprintf("%s.%d", it.ItemID, it.Resends)
	}
	return it.ItemID
}

func answerRequest(it inboxItem) string {
	if it.RequestID != "" {
		return it.RequestID
	}
	return it.ItemID
}

// The platform's own rules for ids. They are checked again here, because an id becomes keystrokes
// and a file name on this machine.
var (
	itemIDRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
	requestIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
)

func validIDs(it inboxItem) bool {
	if it.Kind == "answer" { // its item is named after the request
		return requestIDRe.MatchString(it.ItemID) && requestIDRe.MatchString(answerRequest(it))
	}
	return itemIDRe.MatchString(it.ItemID)
}

func (w *worker) receive(items []inboxItem) {
	if len(items) > 0 && !w.remoteAllowed() {
		return // without a receipt they come again
	}
	for _, it := range items {
		key := itemKey(it)
		if h := w.st.Items[key]; h != nil {
			if h.Old {
				w.repeatReceipt(key, *h)
			}
			continue
		}
		if slices.ContainsFunc(w.waiting, func(d delivery) bool { return d.key == key }) {
			continue
		}
		h := handled{Kind: it.Kind, ID: it.ItemID}
		if !validIDs(it) {
			log.Printf("refused an item with a bad id: %.200q", it.ItemID)
			result := "refused"
			if it.Kind == "message" {
				result = "rejected"
			}
			w.settle(key, h, done, result, "the id is not valid")
			continue
		}
		switch it.Kind {
		case "message":
			w.receiveMessage(key, h, it)
		case "answer":
			w.receiveAnswer(key, h, it)
		case "command":
			w.receiveCommand(key, h, it)
		default:
			w.settle(key, h, done, "refused", "unknown kind of item")
		}
	}
}

func (w *worker) repeatReceipt(key string, h handled) {
	if h.Phase == uncertain {
		w.settle(key, h, uncertain, "uncertain", h.Reason)
		return
	}
	w.settle(key, h, done, h.Result, h.Reason)
}

func (w *worker) receiveMessage(key string, h handled, it inboxItem) {
	switch {
	case it.Text == "":
		w.settle(key, h, done, "rejected", "the message is empty")
		return
	case utf8.RuneCountInString(it.Text) > 100_000:
		w.settle(key, h, done, "rejected", "the message is too long")
		return
	}
	w.enqueue(key, h, it.Text)
}

// enqueue puts text in line for the agent, unless its conversation already has it: an earlier
// wake may have delivered it and lost the receipt.
func (w *worker) enqueue(key string, h handled, text string) {
	if w.st.Resumed && agent.Lookup(w.adapter, w.st.Cursor, []string{key})[key] == agent.Present {
		w.st.Items[key] = &h
		w.accept(key)
		return
	}
	composed := agent.Compose(key, text)
	if len(composed) > longText {
		file := filepath.Join(w.dir.files(), key+".txt")
		if err := agent.WriteFile(file, []byte(text)); err != nil {
			log.Printf("message %s: %v", key, err)
			return // it comes again
		}
		composed = agent.Compose(key, "This message is too long for the terminal. Read all of it before you answer, it is in the file "+file)
	}
	w.waiting = append(w.waiting, delivery{key, composed, h})
}

func (w *worker) receiveAnswer(key string, h handled, it inboxItem) {
	id := answerRequest(it)
	a := agent.Answer{Decision: it.Decision, Reason: it.Reason, Answers: it.Answers}
	r, err := agent.ReadRequest(w.dir.requests(), id)
	if err != nil { // asked on another machine, or its folder is gone; the server knows what it was
		r = &agent.Request{ID: id, Kind: it.RequestKind, Title: it.Title, Detail: it.Detail}
		if len(it.Options) > 0 {
			r.Options = it.Options
		}
	}
	if a, err = a.Check(r); err != nil {
		w.settle(key, h, done, "failed", err.Error())
		return
	}
	if slices.Contains(w.st.Requests, id) && w.st.Stopping == "" {
		h.ID, h.Phase, h.At = it.ItemID, typing, time.Now().UTC()
		if err := w.talk.Answer(id, a); err == nil {
			w.st.Items[key] = &h // done when the hook has taken it, see closeRequest
			return
		} else if !errors.Is(err, agent.ErrNotNow) {
			log.Printf("answer to %s: %v", id, err)
		}
		return // the hook has just gone; it comes again when it is clear why
	}
	switch agent.RequestEnd(w.dir.requests(), id) {
	case agent.ClosedWeb:
		w.settle(key, h, done, "done", "")
	case agent.ClosedTerminal:
		w.settle(key, h, done, "refused", "it was answered at the terminal first")
	default:
		w.enqueue(key, h, lateAnswer(r, a))
	}
}

// lateAnswer tells the agent what the person decided after it had stopped waiting. It allows
// nothing by itself.
func lateAnswer(r *agent.Request, a agent.Answer) string {
	detail := r.Detail
	if rs := []rune(detail); len(rs) > 2000 {
		detail = string(rs[:2000]) + "…"
	}
	if r.Kind == "question" {
		if a.Decision == "deny" {
			return "You asked earlier:\n" + detail + "\n\nThe person did not want to answer. " + a.Reason
		}
		var answers map[string]string
		_ = json.Unmarshal(a.Answers, &answers)
		text := "You asked something earlier. The person has answered now:"
		for q, v := range answers {
			text += "\n\n" + q + "\n" + v
		}
		return text
	}
	text := "You asked earlier for permission to use " + r.Title + ":\n" + detail + "\n\nNobody answered in time, so it was not done. "
	if a.Decision == "allow" {
		text += "The person says yes. The request itself has closed, so if you still need this, do it again and you will be asked once more."
	} else {
		text += "The person says no. Do not do it."
	}
	if a.Reason != "" {
		text += "\nThey added: " + a.Reason
	}
	return text
}

func (w *worker) receiveCommand(key string, h handled, it inboxItem) {
	refuse := func(why string) { w.settle(key, h, done, "refused", why) }
	switch it.Type {
	case "interrupt":
		switch {
		case w.st.Held:
			refuse("a person is at the terminal")
		case !w.st.Launched || w.st.Turn == "":
			refuse("nothing is running")
		default:
			if err := w.talk.Interrupt(); err != nil {
				refuse(err.Error())
				return
			}
			h.Phase, h.At = typing, time.Now().UTC()
			w.st.Items[key] = &h // done when the turn ends as interrupted, see endTurn
		}
	case "sleep":
		why := w.busy()
		if len(w.st.Requests) > 0 && !w.st.Held {
			why = "" // it would sleep by itself soon, and the request stays open
		}
		if len(w.waiting) > 0 {
			why = "a message is on its way"
		}
		if !w.st.Ready {
			why = "the agent is starting"
		}
		if why != "" {
			refuse(why)
			return
		}
		w.settle(key, h, done, "done", "")
		w.stop(stopSleep)
	case "shell":
		refuse("shell commands are not available yet")
	default:
		refuse("unknown command")
	}
}

// deliver types the next message when the agent can take it. One at a time, in order.
func (w *worker) deliver(ctx context.Context) error {
	if !w.st.Ready || w.st.Stopping != "" || w.st.Held || len(w.waiting) == 0 || time.Now().Before(w.notNow) {
		return nil
	}
	for _, h := range w.st.Items {
		if h.Phase == typing && h.Kind == "message" {
			return nil
		}
	}
	if !w.remoteAllowed() {
		w.waiting = nil // the server still has them, and the thread may sleep meanwhile
		return nil
	}
	d := w.waiting[0]
	err := w.talk.Deliver(ctx, d.text, func() error {
		// On disk before the first keystroke: whatever happens now, it is never typed twice.
		d.item.Phase, d.item.At = typing, time.Now().UTC()
		w.st.Items[d.key] = &d.item
		return w.save()
	})
	if _, written := w.st.Items[d.key]; !written {
		if !errors.Is(err, agent.ErrNotNow) {
			return err
		}
		w.notNow = time.Now().Add(400 * time.Millisecond)
		return nil
	}
	w.waiting = w.waiting[1:]
	if err != nil {
		log.Printf("message %s: %v", d.key, err)
		if !errors.Is(err, agent.ErrUnsure) {
			return err
		}
	}
	return nil
}
