// Package acp lets a client of the Agent Client Protocol talk to an agent that runs in its real
// terminal. hub, session, model and store are the core: they know sessions, prompts and receipts,
// and no protocol version. rpc.go is JSON-RPC, and v2.go is version 2 of the protocol.
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pksorensen/vibecast/internal/agent"
	"github.com/pksorensen/vibecast/internal/thread"
	"github.com/pksorensen/vibecast/internal/util"
)

// Problem is an error the client is told about.
type Problem struct {
	Kind    problemKind
	Message string
	Pid     int
}

type problemKind string

const (
	badInput      problemKind = "bad_input"
	noSession     problemKind = "no_session"
	stillOpening  problemKind = "still_opening"
	signIn        problemKind = "sign_in"
	cancelled     problemKind = "cancelled"
	agentMissing  problemKind = "agent_missing"
	needsTerminal problemKind = "needs_terminal"
	notDelivered  problemKind = "not_delivered"
	uncertain     problemKind = "uncertain"
	agentEnded    problemKind = "agent_ended"
	inUse         problemKind = "in_use"
	internal      problemKind = "internal"
)

func (p *Problem) Error() string { return p.Message }

func problem(k problemKind, format string, args ...any) *Problem {
	return &Problem{Kind: k, Message: firstLine(fmt.Sprintf(format, args...), 400)}
}

// asProblem keeps a Problem as it is.
func asProblem(err error) *Problem {
	var p *Problem
	var other thread.InUse
	switch {
	case err == nil:
		return nil
	case errors.As(err, &p):
		return p
	case errors.As(err, &other):
		return &Problem{Kind: inUse, Pid: other.Pid, Message: err.Error()}
	}
	return problem(internal, "%v", err)
}

func firstLine(s string, max int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return strings.TrimSpace(s)
}

type workState string

const (
	idle           workState = "idle"
	running        workState = "running"
	requiresAction workState = "requires_action"
)

type outcome string

const (
	completed   outcome = "completed"
	failed      outcome = "failed"
	interrupted outcome = "interrupted"
)

// front is the side that speaks the protocol. Calls for one session come in order, and none may block.
type front interface {
	entry(session string, e *entry)
	// state tells what the session does. how is set when work has just ended.
	state(session string, st workState, how outcome, why *Problem)
	info(session, title string, updated time.Time)
	notice(session, title, detail string)
	replayed(session string)
	// ask wants an answer through hub.answer. withdraw takes the question back.
	ask(session string, r *agent.Request, tool *entry)
	withdraw(session, request string)
	canShowForms() bool
}

// Options are what the command line says.
type Options struct {
	Agent agent.ThreadAdapter
	State string
	Keep  time.Duration // how long an agent may work on after its client has gone
}

type hub struct {
	Options
	front front

	mu       sync.Mutex
	sessions map[string]*session
	leaving  bool // the client has gone, and nothing may begin any more

	ready sync.Mutex // one check of the agent at a time
	bin   string
}

func newHub(o Options) *hub { return &hub{Options: o, sessions: map[string]*session{}} }

// preflight finds the agent and makes sure that it is signed in. A good answer is kept until a
// session finds out that the sign-in is gone.
func (h *hub) preflight(ctx context.Context) (string, error) {
	h.ready.Lock()
	defer h.ready.Unlock()
	if h.bin != "" {
		return h.bin, nil
	}
	name := h.Agent.BinaryName()
	bin, err := exec.LookPath(name)
	if err != nil {
		return "", problem(agentMissing, "%s is not installed", name)
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		return "", problem(agentMissing, "tmux is not installed")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	r, err := h.Agent.Preflight(ctx, bin)
	switch {
	case err != nil:
		return "", problem(agentMissing, "%s does not work: %v", name, err)
	case !r.Ready:
		return "", problem(signIn, "%s", r.Reason)
	}
	h.bin = bin
	return bin, nil
}

func (h *hub) forgetSignIn() {
	h.ready.Lock()
	h.bin = ""
	h.ready.Unlock()
}

func (h *hub) find(id string) *session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[id]
}

func (h *hub) remove(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.id] == s {
		delete(h.sessions, s.id)
	}
}

func errLeaving() *Problem { return problem(internal, "vibecast is ending") }

// create starts an agent with a new conversation. done is called when it is ready.
func (h *hub) create(folder string, done func(id string, err *Problem)) (abort func()) {
	conv := h.Agent.NewSessionID()
	id := conv
	if id == "" {
		id = util.GenerateUUIDv4() // the agent names its conversation later, and the client needs a name now
	}
	s := newSession(h, id)
	s.rec = &record{SessionID: id, AgentKind: h.Agent.Kind(), Folder: folder, CreatedAt: time.Now().UTC(), Conversations: []conversation{{ID: conv}}}
	h.mu.Lock()
	leaving := h.leaving
	if !leaving {
		h.sessions[id] = s
	}
	h.mu.Unlock()
	if leaving {
		done("", errLeaving())
		return func() {}
	}
	s.do(func() { s.create(func(err *Problem) { done(id, err) }) })
	go s.run()
	return func() { s.do(s.abort) }
}

// open takes up a session that was made here before.
func (h *hub) open(id, folder string, replay bool, done func(*Problem)) (abort func()) {
	ctx, cancel := context.WithCancel(context.Background())
	h.take(ctx, id, folder, replay, done)
	return func() {
		cancel()
		if s := h.find(id); s != nil {
			s.do(s.abort)
		}
	}
}

func (h *hub) take(ctx context.Context, id, folder string, replay bool, done func(*Problem)) {
	h.mu.Lock()
	s, leaving := h.sessions[id], h.leaving
	fresh := s == nil && !leaving
	if fresh {
		s = newSession(h, id)
		h.sessions[id] = s
	}
	h.mu.Unlock()
	switch {
	case leaving:
		done(errLeaving())
	case fresh:
		s.do(func() { s.open(ctx, folder, replay, done) })
		go s.run()
	default:
		s.do(func() {
			if s.over || s.closing || s.leaving { // it is being ended, and can be opened when that is done
				s.whenOver(func() { h.take(ctx, id, folder, replay, done) })
				return
			}
			s.reopen(folder, replay, done)
		})
	}
}

// prompt queues a message. done is called when it is in the conversation, or never will be.
func (h *hub) prompt(id, key, text string, blocks json.RawMessage, done func(messageID string, err *Problem)) (withdraw func()) {
	h.mu.Lock()
	s, leaving := h.sessions[id], h.leaving
	h.mu.Unlock()
	if leaving {
		done("", errLeaving())
		return func() {}
	}
	if s == nil {
		done("", problem(noSession, "no active session has this id"))
		return func() {}
	}
	p := &prompt{id: messageID(id, key), text: text, blocks: blocks, done: []func(string, *Problem){done}}
	s.do(func() { s.prompt(p) })
	return func() { s.do(func() { s.withdraw(p.id) }) }
}

func (h *hub) cancel(id string) {
	if s := h.find(id); s != nil {
		s.do(s.cancel)
	}
}

// close ends a session's work and its agent. The conversation can be opened again.
func (h *hub) close(id string, done func()) {
	if s := h.find(id); s != nil {
		s.do(func() { s.close(done) })
		return
	}
	done()
}

func (h *hub) answer(id, request string, a agent.Answer) {
	if s := h.find(id); s != nil {
		s.do(func() { s.answer(request, a) })
	}
}

// drop is for when the client has gone. It returns when all sessions are looked after.
func (h *hub) drop() {
	h.mu.Lock()
	h.leaving = true
	var all []*session
	for _, s := range h.sessions {
		all = append(all, s)
	}
	h.mu.Unlock()
	for _, s := range all {
		s.do(s.drop)
	}
	for _, s := range all {
		<-s.ended
	}
}

func sameFolder(a, b string) bool {
	clean := func(p string) string {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			return real
		}
		return filepath.Clean(p)
	}
	return clean(a) == clean(b)
}
