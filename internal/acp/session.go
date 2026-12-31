package acp

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/pksorensen/vibecast/internal/agent"
	"github.com/pksorensen/vibecast/internal/thread"
)

const (
	tickBusy    = 100 * time.Millisecond
	tickIdle    = 250 * time.Millisecond
	escapeAgain = 5 * time.Second  // after an Escape that did not stop the agent
	giveUpStop  = 20 * time.Second // then the agent is ended instead
	hookLimit   = 12 * time.Hour   // how long the agent waits for a person's answer
)

type phase int

const (
	off phase = iota // no agent
	starting
	awake
	stopping
)

// prompt is a message from the client on its way into the conversation. Until Enter is pressed it
// can be taken back; from then on only the transcript, or the end of the agent, says what became of it.
type prompt struct {
	id     string
	text   string
	blocks json.RawMessage
	done   []func(id string, err *Problem)

	withdrawn bool   // by the client
	sent      bool   // Enter was pressed, or may have been
	submitted bool   // the agent has said that it got it, which is not yet the conversation
	turn      string // the turn it was submitted in, "" for one that had to wait behind another
	nudged    bool
	at        time.Time
}

func (p *prompt) settle(err *Problem) {
	for _, f := range p.done {
		f(p.id, err)
	}
	p.done = nil
}

// ask is a request that waits for a person.
type ask struct {
	*agent.Request
	tool       *entry
	shown      bool
	expired    bool // the hook gave up, and only the dialog in the terminal is left
	background bool
	own        bool      // the tool call is known from this request only, so nothing will tell its end
	gone       time.Time // when the hook was first seen dead
}

type ending struct {
	turn string
	how  outcome
	why  *Problem
}

type cancelling struct {
	since, escape time.Time
	asks          []string
}

// session is one conversation and the agent that has it. Everything is done by one goroutine, in
// run. What takes long runs in a job beside it, one at a time; while a job runs, only that touches
// the host.
type session struct {
	hub   *hub
	id    string
	rec   *record
	host  *thread.Host
	ended chan struct{}

	mu   sync.Mutex
	ops  []func()
	dead bool // the loop has ended, and ops are done by who asks
	wake chan struct{}

	working bool
	stopJob context.CancelFunc
	after   []func() // when no job runs
	atEnd   []func() // when the session is over

	phase   phase
	started time.Time
	blocked time.Time // when the start was last checked
	talk    agent.Session
	cur     agent.Cursor

	live    bool // the client gets updates
	opening func(*Problem)
	loading bool // the session is being read from disk, and most fields are not set yet
	stopIt  bool // the client cancelled the work before it could be told about it
	made    bool // by the request that is being answered, so a failure leaves nothing
	closing bool
	leaving bool
	over    bool
	unread  bool // an agent was taken over and we do not know what it does

	tl     timeline
	blocks map[string]json.RawMessage
	said   workState
	turn   string // open in the agent. It is not shown before it has left something in the conversation
	past   []string
	ending *ending
	asks   []*ask

	queue      []*prompt
	typed      *prompt
	left       string // the prompt whose text may be in the input box, never sent
	notBefore  time.Time
	refused    time.Time // since when the agent takes no text
	noticed    bool
	background int
	last       time.Time // the last sign of life
	cancelling *cancelling
	why        *Problem // of the agent's end, when we know better than its exit code
}

func newSession(h *hub, id string) *session {
	return &session{hub: h, id: id, ended: make(chan struct{}), wake: make(chan struct{}, 1), said: idle, blocks: map[string]json.RawMessage{}}
}

// ── The loop ─────────────────────────────────────────────────────────────────

// do runs f in the session's goroutine.
func (s *session) do(f func()) {
	s.mu.Lock()
	if s.dead {
		s.mu.Unlock()
		f()
		return
	}
	s.ops = append(s.ops, f)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *session) run() {
	defer close(s.ended)
	for {
		s.mu.Lock()
		ops := s.ops
		s.ops = nil
		s.dead = s.over && len(ops) == 0
		s.mu.Unlock()
		for _, f := range ops {
			f()
		}
		if s.dead {
			return
		}
		if !s.over {
			s.tick()
		}
		if s.over {
			continue // until the latecomers are told
		}
		wait := tickBusy
		if !s.loading && (s.phase == off || s.phase == awake && s.quiet() && len(s.queue) == 0) {
			wait = tickIdle
		}
		select {
		case <-s.wake:
		case <-time.After(wait):
		}
	}
}

// job runs f beside the loop, and what it returns in the loop.
func (s *session) job(f func(ctx context.Context) func()) {
	ctx, cancel := context.WithCancel(context.Background())
	s.working, s.stopJob = true, cancel
	go func() {
		then := f(ctx)
		cancel()
		s.do(func() {
			s.working = false
			then()
		})
	}()
}

func (s *session) whenFree(f func()) { s.after = append(s.after, f) }

// whenOver calls f when nothing of the session is left in this process.
func (s *session) whenOver(f func()) {
	if s.over {
		f()
		return
	}
	s.atEnd = append(s.atEnd, f)
}

func (s *session) tick() {
	if !s.working && len(s.after) > 0 {
		f := s.after[0]
		s.after = s.after[1:]
		f()
		s.do(func() {}) // go round again at once
		return
	}
	if s.loading {
		return
	}
	if s.phase == awake || s.phase == starting && s.talk != nil {
		news := s.read()
		if !s.working {
			if code, ended := s.host.Exited(false); ended {
				if s.why == nil && code >= 0 {
					s.why = problem(agentEnded, "the agent has ended (exit code %d)", code)
				}
				s.stopAgent(0, nil)
				return
			}
		}
		if s.phase == starting {
			s.checkStart()
			return
		}
		if !news && s.ending != nil {
			s.finish()
		}
		if s.why != nil && s.turn == "" && s.ending == nil && !s.working {
			s.stopAgent(3*time.Second, nil) // the sign-in is gone. The next prompt finds out whether it is back
			return
		}
		s.checkAsks()
		s.checkCancel()
		s.checkTyped()
		s.checkBox()
	}
	s.next()
}

// quiet says that the agent does nothing for the conversation.
func (s *session) quiet() bool {
	return s.turn == "" && s.ending == nil && s.typed == nil && s.said == idle
}

// ── Opening ──────────────────────────────────────────────────────────────────

func (s *session) create(done func(*Problem)) {
	s.opening, s.made = done, true
	s.start()
}

func (s *session) open(asked context.Context, folder string, replay bool, done func(*Problem)) {
	s.opening = done
	if asked.Err() != nil {
		s.abort()
		return
	}
	s.loading = true
	s.job(func(ctx context.Context) func() {
		f, err := takeUp(ctx, s.hub, s.id, folder)
		return func() {
			s.loading = false
			// Also when it failed, because quit lets go of the host.
			s.host, s.rec, s.talk, s.cur, s.tl, s.blocks = f.host, f.rec, f.talk, f.cur, f.tl, f.blocks
			if f.talk != nil {
				s.phase, s.unread = awake, true
			}
			if err := asProblem(err); err != nil {
				s.failOpening(err)
				return
			}
			if s.opening != nil && !s.closing {
				s.settleAdopted()
			}
			if s.opening == nil {
				return // nobody wants it any more, and what ends it waits for us
			}
			s.sync(replay)
		}
	})
}

// found is a session as it is on disk. The job that reads it touches nothing of the session.
type found struct {
	host   *thread.Host // set when we own it
	rec    *record
	talk   agent.Session // nil when no agent runs
	cur    agent.Cursor
	tl     timeline
	blocks map[string]json.RawMessage
}

// takeUp finds the session on disk, and the agent an earlier owner left running.
func takeUp(ctx context.Context, h *hub, id, folder string) (f found, err error) {
	none := problem(noSession, "there is no session with this id")
	name := folderName(h.Agent.Kind(), id)
	path := filepath.Join(h.State, name)
	r, err := readRecord(path)
	if err != nil || r.SessionID != id {
		return f, none
	}
	if !sameFolder(r.Folder, folder) {
		return f, problem(badInput, "cwd is not the folder of this session")
	}
	host, err := thread.OpenHost(h.State, name)
	if err != nil {
		return f, err
	}
	// The parent of an agent holds the lock for as long as it takes to end one.
	if err := host.Own(ctx, 12*time.Second, string(h.Agent.Kind()), r.Folder); err != nil {
		return f, err
	}
	f.host = host
	if f.rec, err = readRecord(path); err != nil {
		return f, none
	}
	if host.Adopt() {
		f.talk = h.Agent.Attach(host.Runtime())
	} else if pid := h.Agent.OpenBy(f.rec.last().ID); pid != 0 {
		return f, &Problem{Kind: inUse, Pid: pid, Message: "the conversation is open in another terminal"}
	}
	if f.talk == nil && host.Gen() != "" && f.rec.follow(sessionsOf(h.Agent.Attach(host.Runtime()))) {
		if err := agent.WriteJSON(host.Path("session.json"), f.rec); err != nil {
			return f, err
		}
	}
	err = f.load(h.Agent)
	return f, err
}

// load builds the timeline from the transcripts. With a running agent it stops where that one
// began, and the agent's own events tell the rest.
func (f *found) load(a agent.ThreadAdapter) error {
	agentRuns := f.talk != nil
	f.blocks = map[string]json.RawMessage{}
	for _, t := range readPrompts(f.host.Path("prompts.jsonl")) {
		if t.Blocks != nil {
			f.blocks[t.ID] = t.Blocks
		}
	}
	upTo := int64(-1)
	chain := f.rec.Conversations
	if agentRuns {
		var l launched
		if err := agent.ReadJSON(filepath.Join(f.host.Gen(), "start.json"), &l); err != nil || l.Conversation >= len(chain) {
			return problem(internal, "the state of the running agent cannot be read")
		}
		f.rec.Conversations = slices.Clone(chain[:l.Conversation+1])
		f.cur, upTo = l.Cursor, l.Cursor.Offset
	}
	for i := range f.rec.Conversations {
		c := &f.rec.Conversations[i]
		file := transcript(a, c)
		if _, err := os.Stat(file); err != nil {
			if c.Begun && !agentRuns {
				return problem(noSession, "the agent no longer has this conversation")
			}
			continue
		}
		last, until := i == len(f.rec.Conversations)-1, int64(0)
		limit := int64(-1)
		if last {
			limit = upTo
		}
		if i+1 < len(chain) {
			until = chain[i+1].Since
		}
		events, end, err := agent.History(a, file, 0, limit)
		if err != nil {
			return err
		}
		for _, e := range events {
			if at := e.At.UnixNano(); !e.At.IsZero() && (at < c.Since || until > 0 && at >= until) {
				continue
			}
			f.tl.apply(e, f.blocks)
			c.Begun = c.Begun || e.Type == agent.EventMessage
		}
		if last && !agentRuns {
			f.cur = agent.Cursor{Session: c.ID, File: file, Offset: end}
		}
	}
	f.tl.closeTools(toolCancelled, true)
	return nil
}

// settleAdopted brings the session up to date with an agent that ran on without us.
func (s *session) settleAdopted() {
	if s.phase != awake {
		return
	}
	s.unread = false
	s.last = time.Now()
	// The last prompt may not be in the conversation. What the agent did since then tells, and until
	// then nothing else is typed. Without the line before Enter it was not sent, for certain; how the
	// box looks does not say it, because the screen can be behind.
	if t := lastTyped(readPrompts(s.host.Path("prompts.jsonl"))); t.ID != "" && !t.End && t.Gen == filepath.Base(s.host.Gen()) {
		if t.Entered {
			s.typed = &prompt{id: t.ID, blocks: t.Blocks, sent: true, at: time.Now()}
		} else {
			s.left = t.ID
		}
	}
	s.readAll(2 * time.Second)
	if s.ending != nil {
		s.finish()
	}
	s.checkAsks()
	s.save()
}

// sync tells the client all it needs, in the order it can use it.
func (s *session) sync(replay bool) {
	s.live = true
	f := s.hub.front
	if replay {
		for _, e := range s.tl.entries {
			f.entry(s.id, e)
		}
		f.replayed(s.id)
	}
	updated := s.rec.CreatedAt
	if st, err := os.Stat(s.cur.File); err == nil {
		updated = st.ModTime()
	}
	f.info(s.id, s.rec.Title, updated)
	f.state(s.id, s.said, "", nil)
	done := s.opening
	s.opening = nil
	done(nil)
	for _, a := range slices.Clone(s.asks) {
		s.show(a)
	}
	if s.stopIt {
		s.stopIt = false
		s.cancel()
	}
}

// reopen is for a session that is open here already.
func (s *session) reopen(folder string, replay bool, done func(*Problem)) {
	switch {
	case s.opening != nil:
		done(problem(stillOpening, "the session is still being opened"))
	case !sameFolder(s.rec.Folder, folder):
		done(problem(badInput, "cwd is not the folder of this session"))
	default:
		s.opening = done
		s.sync(replay)
	}
}

// abort is for a client that no longer wants the session it asked for.
func (s *session) abort() {
	if s.opening != nil {
		s.failOpening(problem(cancelled, "the request was cancelled"))
	}
}

func (s *session) failOpening(err *Problem) {
	done := s.opening
	s.opening = nil
	if s.closing || s.leaving {
		return // ended there
	}
	s.leaving = true
	if done != nil {
		s.whenOver(func() { done(err) }) // the client is told when nothing is left
	}
	if s.working {
		s.stopJob()
	}
	s.whenFree(func() {
		// An agent from an earlier owner goes on, if only the opening failed.
		if s.phase == awake && !s.made && !s.closing {
			s.quit()
			return
		}
		s.stopAgent(3*time.Second, s.quit)
	})
}

// quit is the end of the session in this process.
func (s *session) quit() {
	s.dropQueue()
	if s.host != nil {
		if s.made && s.phase == off {
			_ = s.host.Remove()
		}
		s.host.Release()
	}
	s.over = true
	s.hub.remove(s)
	for _, f := range s.atEnd {
		f()
	}
	s.atEnd = nil
}

func (s *session) save() {
	if err := agent.WriteJSON(s.host.Path("session.json"), s.rec); err != nil {
		log.Printf("session %s: %v", s.id, err)
	}
}

// ── The agent ────────────────────────────────────────────────────────────────

// start gets an agent running with the session's newest conversation.
func (s *session) start() {
	s.phase, s.talk, s.why, s.noticed = starting, nil, nil, false
	s.started, s.blocked, s.refused = time.Now(), time.Time{}, time.Time{}
	if last := s.rec.last(); agent.NamesItself(s.hub.Agent) && !last.Begun && last.ID != "" {
		*last = conversation{} // nothing was said in it, and the agent will name a new one
		s.cur = agent.Cursor{}
		s.save()
	}
	conv, cur, n, rec, host := *s.rec.last(), s.cur, len(s.rec.Conversations)-1, *s.rec, s.host
	s.job(func(ctx context.Context) func() {
		var missed []agent.Event
		err := func() error {
			bin, err := s.hub.preflight(ctx)
			if err != nil {
				return err
			}
			if host == nil {
				h, err := thread.OpenHost(s.hub.State, folderName(rec.AgentKind, s.id))
				if err != nil {
					return err
				}
				if err := h.Own(ctx, 0, string(rec.AgentKind), rec.Folder); err != nil {
					return err
				}
				host = h
				if err := agent.WriteJSON(host.Path("session.json"), rec); err != nil {
					return err
				}
			}
			if pid := s.hub.Agent.OpenBy(conv.ID); pid != 0 {
				return &Problem{Kind: inUse, Pid: pid, Message: "the conversation is open in another terminal"}
			}
			// Somebody may have gone on with it by hand since we last looked.
			cur = agent.Cursor{Session: conv.ID, File: transcript(s.hub.Agent, &conv), Offset: cur.Offset}
			if cur.File != "" {
				if missed, cur.Offset, err = agent.History(s.hub.Agent, cur.File, cur.Offset, -1); err != nil {
					return err
				}
			}
			if ctx.Err() != nil {
				return problem(cancelled, "the request was cancelled")
			}
			return host.Start(thread.Launch{
				Adapter: s.hub.Agent, Bin: bin, SessionID: conv.ID, Resume: conv.Begun, HookLimit: hookLimit, Keep: s.hub.Keep,
				Before: func(gen string) error {
					return agent.WriteJSON(filepath.Join(gen, "start.json"), launched{n, cur})
				},
			})
		}()
		return func() {
			s.host = host
			for _, e := range missed {
				if e := s.tl.apply(e, s.blocks); e != nil && s.live {
					s.hub.front.entry(s.id, e)
				}
			}
			if err != nil {
				s.failStart(asProblem(err))
				return
			}
			s.started, s.cur = time.Now(), cur
			s.talk = s.hub.Agent.Attach(s.host.Runtime())
		}
	})
}

// checkStart waits for the agent to say that it is ready. ready is called from onSession, but an
// agent that names its conversation says nothing before the first message, so its screen decides.
func (s *session) checkStart() {
	if s.working || time.Since(s.started) < time.Second || time.Since(s.blocked) < 700*time.Millisecond {
		return
	}
	s.blocked = time.Now()
	if why := s.talk.Blocked(); why != "" {
		s.failStart(problem(needsTerminal, "the agent needs a person before it can start: %s. Run %s once in %s", why, s.hub.Agent.BinaryName(), s.rec.Folder))
	} else if agent.NamesItself(s.hub.Agent) && s.talk.Ready() {
		s.ready()
	} else if time.Since(s.started) > s.host.ReadyWithin() {
		log.Printf("session %s: the agent did not start. Its screen:\n%s", s.id, s.host.Screen())
		s.failStart(problem(needsTerminal, "the agent did not start in %v. Run %s once in %s to see why", s.host.ReadyWithin(), s.hub.Agent.BinaryName(), s.rec.Folder))
	}
}

func (s *session) failStart(err *Problem) {
	if s.opening != nil {
		s.failOpening(err)
		return
	}
	s.why = err
	s.stopAgent(3*time.Second, nil)
}

func (s *session) ready() {
	s.phase = awake
	s.last = time.Now()
	if s.opening != nil {
		done := s.opening
		s.opening, s.live, s.made = nil, true, false
		log.Printf("session %s: open its terminal with %s", s.id, AttachCommand(s.id))
		done(nil)
	}
}

// stopAgent ends the agent, if there is one, and settles what it leaves open.
func (s *session) stopAgent(grace time.Duration, then func()) {
	if s.phase == off || s.host == nil {
		s.phase = off
		if then != nil {
			then()
		}
		return
	}
	atStart := s.phase == starting
	s.phase = stopping
	s.job(func(context.Context) func() {
		s.host.Stop(grace)
		return func() {
			if s.talk != nil {
				s.readAll(2 * time.Second)
			}
			s.agentGone(atStart)
			if then != nil {
				then()
			}
		}
	})
}

func (s *session) agentGone(atStart bool) {
	why := s.why
	s.why, s.phase, s.background, s.left = nil, off, 0, ""
	if why == nil {
		why = problem(agentEnded, "the agent has ended")
	}
	if s.ending == nil && (s.turn != "" || s.said != idle) {
		s.ending = &ending{how: failed, why: why}
	}
	if s.typed != nil {
		s.lookUp(why)
	}
	if s.ending != nil {
		s.finish()
	}
	for _, a := range slices.Clone(s.asks) {
		s.dropAsk(a)
	}
	for _, e := range s.tl.closeTools(toolFailed, true) {
		s.tell(e)
	}
	s.cancelling = nil
	if atStart { // the same would happen to the others
		for _, p := range s.queue {
			p.settle(why)
		}
		s.queue = nil
	}
}

// ── What the agent does ──────────────────────────────────────────────────────

func (s *session) read() (news bool) {
	for i := 0; i < 50; i++ {
		events, cur, err := s.talk.Events(s.cur)
		if err != nil {
			log.Printf("session %s: reading what the agent did: %v", s.id, err)
			return news
		}
		same := cur == s.cur
		for _, e := range events {
			s.on(e)
		}
		s.cur = cur
		if c := s.rec.last(); c.File == "" && cur.File != "" && cur.Session == c.ID {
			c.File = cur.File
			s.save()
		}
		if same {
			return news
		}
		news = true
	}
	return news
}

// readAll reads until nothing is left. The agent's last words may trail the hook that ends a turn.
func (s *session) readAll(within time.Duration) {
	for end := time.Now().Add(within); ; time.Sleep(50 * time.Millisecond) {
		s.read()
		st, err := os.Stat(filepath.Join(s.host.Gen(), "hooks.jsonl"))
		if err != nil || s.cur.Hooks >= st.Size() || time.Now().After(end) {
			return
		}
	}
}

func (s *session) on(e agent.Event) {
	if e.Old {
		return // it was there before the terminal came to that conversation
	}
	s.last = time.Now()
	switch e.Type {
	case agent.EventSession:
		s.onSession(e)
	case agent.EventBackground:
		s.background = e.Count
	case agent.EventLogin:
		s.why = problem(signIn, "%s", e.Reason)
		s.hub.forgetSignIn()
	case agent.EventRequest:
		s.onRequest(e.Request)
	case agent.EventSubmitted:
		if s.typed != nil && slices.Contains(e.Keys, s.typed.id) {
			s.typed.submitted, s.typed.turn = true, e.TurnID
		}
	case agent.EventTurn:
		if e.Agent == "" {
			s.openTurn(e)
		}
	case agent.EventTurnEnded:
		if e.Agent == "" {
			s.endTurn(e)
		}
	case agent.EventMessage, agent.EventText, agent.EventToolStarted, agent.EventToolEnded:
		s.onEntry(e)
	}
}

func (s *session) onSession(e agent.Event) {
	if s.phase == starting {
		if last := s.rec.last(); last.ID != "" && e.Session != last.ID {
			s.failStart(problem(internal, "the agent started another conversation than it was asked to"))
			return
		}
		s.ready()
	}
	last := s.rec.last()
	if last.ID == "" {
		last.ID, last.Since = e.Session, e.At.UnixNano()
		if s.live {
			s.save()
		}
	}
	if e.Session == last.ID {
		return
	}
	if s.turn != "" || s.ending != nil {
		s.ending = &ending{how: interrupted}
		s.finish()
	}
	s.rec.Conversations = append(s.rec.Conversations, conversation{ID: e.Session, Since: e.At.UnixNano()})
	if s.live {
		s.save()
	}
	s.notice("The terminal has another conversation now", "It was changed in the terminal. New messages go there.")
}

func (s *session) onEntry(e agent.Event) {
	if e.Type == agent.EventToolEnded && e.Agent == "" && e.Tool.Name != "" && s.tl.get(toolEntry, e.Tool.ID) == nil {
		// Its beginning was never told, but the request for it was shown as a call. That is this one.
		if had := s.tl.toolFor(e.Tool.Name, e.Tool.Summary); had != nil && had.own {
			same := *e.Tool
			same.ID, e.Tool = had.ID, &same
		}
	}
	if e.Type != agent.EventMessage {
		s.dropExpired()
	}
	if e.Type == agent.EventToolEnded && !e.Tool.OK && s.cancelling != nil {
		// Stopped, not gone wrong.
		if had := s.tl.get(toolEntry, e.Tool.ID); had != nil && had.open() {
			had.Status = toolCancelled
			s.tell(had)
		}
		return
	}
	new := s.tl.apply(e, s.blocks)
	if new == nil {
		return
	}
	s.tell(new)
	if new.Kind == userEntry {
		if c := s.rec.last(); !c.Begun {
			c.Begun = true
			if s.rec.Title == "" {
				if s.rec.Title = s.tl.title(); s.live && s.rec.Title != "" {
					s.hub.front.info(s.id, s.rec.Title, time.Now())
				}
			}
			s.save()
		}
		if s.typed != nil && s.typed.id == new.ID {
			s.typed.settle(nil)
			s.typed = nil
		}
		if s.left == new.ID {
			s.left = "" // a person found it in the box and sent it
		}
	}
	if e.Agent == "" && !slices.Contains(s.past, e.TurnID) {
		s.showWork()
	}
}

func (s *session) tell(e *entry) {
	if s.live {
		s.hub.front.entry(s.id, e)
	}
}

func (s *session) setState(st workState, how outcome, why *Problem) {
	if s.said == st {
		return
	}
	s.said = st
	if s.live {
		s.hub.front.state(s.id, st, how, why)
	}
}

func (s *session) showWork() {
	if s.ending == nil && s.said == idle {
		s.setState(running, "", nil)
	}
}

// openTurn notes that the agent works. A message's turn is shown when the message is in the
// conversation: a hook of the person's own may still refuse it.
func (s *session) openTurn(e agent.Event) {
	if e.TurnID == "" || e.TurnID == s.turn || slices.Contains(s.past, e.TurnID) {
		return
	}
	if s.turn != "" && s.ending == nil {
		s.ending = &ending{turn: s.turn, how: completed} // it did not say how that one ended
	}
	if s.ending != nil {
		s.finish()
	}
	s.turn = e.TurnID
	if e.Origin != "message" && e.Origin != "terminal" {
		s.showWork()
	}
}

func (s *session) endTurn(e agent.Event) {
	id := e.TurnID
	if id == "" {
		id = s.turn
	}
	if slices.Contains(s.past, id) {
		return
	}
	if s.past = append(s.past, id); len(s.past) > 50 {
		s.past = s.past[1:]
	}
	if s.turn != "" && id != s.turn {
		return
	}
	s.ending = &ending{turn: id, how: outcome(e.Outcome)}
	if e.Outcome == string(failed) {
		s.ending.why = problem(internal, "the agent could not finish: %s", e.Reason)
	}
}

// finish reports the end of the open turn. It waits until all the turn has left is read.
func (s *session) finish() {
	end, turn := s.ending, s.ending.turn
	s.ending, s.turn = nil, ""
	if s.cancelling != nil {
		end = &ending{how: interrupted}
	} else if end.how == failed && s.why != nil {
		end.why = s.why
	}
	for _, a := range slices.Clone(s.asks) {
		if !a.background {
			if a.tool != nil && a.tool.open() {
				a.tool.Status = toolCancelled // nobody has seen an answer
				s.tell(a.tool)
			}
			s.dropAsk(a)
		}
	}
	status := toolCompleted
	switch end.how {
	case failed:
		status = toolFailed
	case interrupted:
		status = toolCancelled
	}
	for _, e := range s.tl.closeTools(status, false) {
		s.tell(e)
	}
	// The end of another turn says nothing: the message may have come in the middle of that one.
	if p := s.typed; p != nil && p.submitted && p.turn == turn && s.phase == awake {
		s.lookUp(problem(notDelivered, "the agent did not take the message"))
	}
	s.setState(idle, end.how, end.why)
	if s.typed == nil {
		s.cancelling = nil
	}
}

// ── Requests ─────────────────────────────────────────────────────────────────

func (s *session) onRequest(r *agent.Request) {
	if agent.RequestEnd(s.host.Requests(), r.ID) != "" {
		return
	}
	a := &ask{Request: r, background: r.Agent != ""}
	if a.tool = s.tl.get(toolEntry, r.ToolID); a.tool == nil && r.ToolID == "" && r.Agent == "" {
		a.tool = s.tl.toolFor(r.Title, r.Detail)
	}
	if a.tool == nil && r.Kind == "permission" {
		id := r.ToolID
		if id == "" {
			id = "tool_" + r.ID
		}
		a.tool = s.tl.add(&entry{Kind: toolEntry, ID: id, Tool: agent.Tool{ID: id, Name: r.Title, Summary: r.Detail}, Status: toolRunning, background: a.background})
		s.tell(a.tool)
		a.own = r.ToolID == ""
		a.tool.own = a.own && !a.background
	}
	if !a.background && s.cancelling != nil {
		s.cancelling.asks = append(s.cancelling.asks, r.ID)
		return // checkCancel answers it
	}
	s.asks = append(s.asks, a)
	if s.live {
		s.show(a)
	} else if !a.background {
		s.said = requiresAction
	}
}

func (s *session) show(a *ask) {
	if a.shown || a.expired {
		return
	}
	if a.Kind == "question" && !s.hub.front.canShowForms() {
		if s.talk.Answer(a.ID, agent.Answer{Decision: agent.AskInText,
			Reason: "No form can be shown here. Ask the question in your reply and stop; the person answers with their next message."}) == nil {
			s.dropAsk(a)
		}
		return
	}
	a.shown = true
	s.hub.front.ask(s.id, a.Request, a.tool)
	if !a.background {
		s.setState(requiresAction, "", nil)
	}
}

func (s *session) answer(id string, answer agent.Answer) {
	i := slices.IndexFunc(s.asks, func(a *ask) bool { return a.ID == id })
	if i < 0 || s.talk == nil {
		return
	}
	a := s.asks[i]
	if s.talk.Answer(id, answer) != nil {
		return // somebody was faster at the terminal; checkAsks sees it
	}
	a.shown = false // it is answered, so there is nothing to take back
	if a.Kind == "permission" && a.tool.open() && (answer.Decision != "allow" || a.own && a.background) {
		if a.tool.Status = toolCompleted; answer.Decision != "allow" {
			a.tool.Status = toolFailed
		}
		s.tell(a.tool)
	}
	s.dropAsk(a)
}

// dropAsk forgets a request, and takes it back from the client when that still has it.
func (s *session) dropAsk(a *ask) {
	s.asks = slices.DeleteFunc(s.asks, func(b *ask) bool { return a == b })
	if a.own && a.background && a.tool.open() {
		a.tool.Status = toolCancelled // nobody has seen an answer
		s.tell(a.tool)
	}
	if a.shown && !a.expired {
		s.hub.front.withdraw(s.id, a.ID)
	}
	if s.said == requiresAction && s.ending == nil && s.cancelling == nil && !slices.ContainsFunc(s.asks, func(b *ask) bool { return !b.background }) {
		s.setState(running, "", nil)
	}
}

func (s *session) dropExpired() {
	for _, a := range slices.Clone(s.asks) {
		if a.expired {
			s.dropAsk(a)
		}
	}
}

// checkAsks finds the requests that were answered in the terminal.
func (s *session) checkAsks() {
	for _, a := range slices.Clone(s.asks) {
		end := agent.RequestEnd(s.host.Requests(), a.ID)
		if end == "" && !a.Hook.Alive() {
			// The agent stops the hook when somebody answers in the terminal.
			if a.gone.IsZero() {
				a.gone = time.Now()
			}
			if time.Since(a.gone) < 500*time.Millisecond {
				continue
			}
			end, _ = agent.CloseRequest(s.host.Requests(), a.ID, agent.ClosedTerminal)
		}
		switch {
		case end == "":
		case end == agent.ClosedExpired && !a.expired:
			if a.shown {
				s.hub.front.withdraw(s.id, a.ID)
			}
			a.expired = true
			s.notice("The agent waits in its terminal", "Its question was open for too long to be answered here. Open the terminal with "+AttachCommand(s.id))
		case end != agent.ClosedExpired:
			s.dropAsk(a)
		}
	}
}

func (s *session) notice(title, detail string) {
	if s.live {
		s.hub.front.notice(s.id, title, detail)
	}
}

// ── Prompts ──────────────────────────────────────────────────────────────────

func (s *session) prompt(p *prompt) {
	switch {
	case s.over || s.closing || s.leaving || s.opening != nil && !s.live:
		p.settle(problem(noSession, "no active session has this id"))
		return
	case s.tl.get(userEntry, p.id) != nil:
		p.settle(nil) // a retry of one that got there
		return
	}
	for _, q := range append(slices.Clone(s.queue), s.typed) {
		if q != nil && q.id == p.id {
			q.done = append(q.done, p.done...)
			return
		}
	}
	s.queue = append(s.queue, p)
}

// withdraw is for a client that takes a prompt back. It is too late once Enter is pressed.
func (s *session) withdraw(id string) {
	for i, p := range s.queue {
		if p.id == id {
			s.queue = slices.Delete(s.queue, i, i+1)
			p.settle(problem(cancelled, "the prompt was withdrawn"))
			return
		}
	}
	if p := s.typed; p != nil && p.id == id && !p.sent {
		p.withdrawn = true
		if s.working {
			s.stopJob()
		}
	}
}

// next types the first prompt in the queue when the agent has nothing else to do. A message typed
// into a running turn would be the agent's to place, and could no longer be taken back.
func (s *session) next() {
	if len(s.queue) == 0 || s.working || s.closing || s.leaving || s.opening != nil || s.cancelling != nil || !s.quiet() || s.left != "" || time.Now().Before(s.notBefore) {
		return
	}
	if s.phase == off {
		s.start()
		return
	}
	if s.phase != awake || s.why != nil {
		return
	}
	p := s.queue[0]
	s.queue = s.queue[1:]
	if s.tl.get(userEntry, p.id) != nil {
		p.settle(nil) // an earlier attempt got there while this one waited
		return
	}
	s.typed, s.blocks[p.id] = p, p.blocks
	s.job(func(ctx context.Context) func() {
		text, err := s.host.Compose(p.id, p.text)
		if err == nil {
			err = s.talk.Deliver(ctx, text, func() error {
				return s.remember(typed{ID: p.id, Blocks: p.blocks, Gen: filepath.Base(s.host.Gen()), At: time.Now().UTC()})
			}, func() error { return s.remember(typed{ID: p.id, Entered: true}) })
		}
		return func() { s.delivered(p, err) }
	})
}

func (s *session) remember(t typed) error {
	line, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return agent.AppendLine(s.host.Path("prompts.jsonl"), line)
}

func (s *session) delivered(p *prompt, err error) {
	switch {
	case err == nil:
		s.refused, s.noticed = time.Time{}, false
		p.sent, p.at = true, time.Now()
	case errors.Is(err, agent.ErrNotNow):
		s.typed = nil
		s.again(p)
	case errors.Is(err, agent.ErrNotSent):
		s.typed, s.left = nil, p.id
		s.again(p)
	case errors.Is(err, agent.ErrUnsure): // tmux failed. The agent's end is probably near
		p.sent, p.at = true, time.Now()
	default:
		s.typed = nil
		p.settle(asProblem(err))
	}
}

// checkBox takes back what we, or an owner that was killed, typed without Enter. While a person has
// the terminal, or a dialog is open, it has to wait, and so does the next prompt.
func (s *session) checkBox() {
	id := s.left
	if id == "" || s.working || s.phase != awake || time.Now().Before(s.notBefore) {
		return
	}
	s.job(func(ctx context.Context) func() {
		err := s.talk.Withdraw(ctx)
		return func() {
			if s.left != id {
				return
			}
			if err != nil {
				s.refusedText()
				return
			}
			_ = s.remember(typed{ID: id, End: true})
			if s.left = ""; len(s.queue) == 0 {
				s.refused = time.Time{}
			}
		}
	})
}

// again puts back a prompt that did not get through, unless nobody wants it any more.
func (s *session) again(p *prompt) {
	if p.withdrawn || s.cancelling != nil || s.closing || s.leaving {
		p.settle(problem(cancelled, "the prompt was cancelled"))
		if s.turn == "" && s.said == idle {
			s.cancelling = nil
		}
		return
	}
	s.queue = append([]*prompt{p}, s.queue...)
	s.refusedText()
}

// refusedText waits a little before the terminal is tried again. If it lasts, the client is told.
func (s *session) refusedText() {
	if s.refused.IsZero() {
		s.refused = time.Now()
	}
	wait := time.Since(s.refused)
	s.notBefore = time.Now().Add(400 * time.Millisecond)
	if wait > 10*time.Second {
		s.notBefore = time.Now().Add(2 * time.Second)
	}
	if s.noticed || len(s.queue) == 0 {
		return
	}
	if s.host.Held() {
		s.noticed = true
		s.notice("The message waits for the terminal", "A person is using it. The message is typed when they leave.")
	} else if wait > 10*time.Second {
		s.noticed = true
		s.notice("The agent does not take the message", "Something else may be open in its terminal. Look with "+AttachCommand(s.id))
	}
}

// checkTyped follows up on a prompt that is not in the conversation yet.
func (s *session) checkTyped() {
	p, within := s.typed, s.host.SubmitWithin()
	if p == nil && s.turn != "" && s.ending == nil && s.said == idle && time.Since(s.last) > within {
		s.past, s.turn = append(s.past, s.turn), "" // a hook refused what a person typed, and nobody told us
	}
	if p == nil || !p.sent || s.working || s.phase != awake {
		return
	}
	if !p.nudged && !p.submitted && s.cancelling == nil && time.Since(p.at) > within/20 {
		p.nudged = true
		_ = s.talk.Nudge()
	}
	if time.Since(p.at) < within || time.Since(s.last) < within || s.host.Held() {
		return
	}
	// The agent's end makes the transcript final, and only then can we say what became of it.
	log.Printf("session %s: no sign of a typed message in %v, ending the agent", s.id, within)
	s.why = problem(notDelivered, "the agent did not take the message")
	s.stopAgent(3*time.Second, nil)
}

// lookUp settles the typed prompt from the transcript when no more is coming.
func (s *session) lookUp(otherwise *Problem) {
	p := s.typed
	s.typed = nil
	if s.cancelling != nil || p.withdrawn {
		otherwise = problem(cancelled, "the prompt was cancelled")
	}
	found := agent.Absent
	if p.sent {
		found = agent.Lookup(s.hub.Agent, s.cur, []string{p.id})[p.id]
	}
	switch found {
	case agent.Present:
		p.settle(nil)
	case agent.Absent:
		_ = s.remember(typed{ID: p.id, End: true})
		p.settle(otherwise)
	default:
		p.settle(problem(uncertain, "the message was typed, but the conversation cannot be read"))
	}
}

// ── Cancel, close, drop ──────────────────────────────────────────────────────

func (s *session) dropQueue() {
	for _, p := range s.queue {
		p.settle(problem(cancelled, "the prompt was cancelled"))
	}
	s.queue = nil
}

func (s *session) cancel() {
	if s.loading {
		s.stopIt = true
		return
	}
	s.dropQueue()
	if s.phase != awake || s.cancelling != nil || s.quiet() {
		return
	}
	s.cancelling = &cancelling{since: time.Now()}
	for _, a := range slices.Clone(s.asks) {
		if !a.background {
			s.cancelling.asks = append(s.cancelling.asks, a.ID)
			s.dropAsk(a)
		}
	}
	if s.typed != nil && !s.typed.sent && s.working {
		s.stopJob()
	}
	s.checkCancel()
}

// checkCancel presses Escape until the turn is over, and ends an agent that does not listen.
// An idle agent gets no Escape: there it can mean something else.
func (s *session) checkCancel() {
	c := s.cancelling
	if c == nil || s.working || s.phase != awake {
		return
	}
	if s.quiet() {
		s.cancelling = nil
		return
	}
	if time.Since(c.since) > giveUpStop {
		log.Printf("session %s: the agent did not stop, ending it", s.id)
		s.stopAgent(3*time.Second, nil)
		return
	}
	if s.ending == nil && time.Since(c.escape) > escapeAgain && (s.turn != "" || s.said != idle || time.Since(c.since) > escapeAgain) {
		c.escape = time.Now()
		if err := s.host.Interrupt(s.hub.Agent); err != nil {
			log.Printf("session %s: Escape: %v", s.id, err)
		}
	}
	for _, id := range c.asks { // after Escape, so that a no does not start another step
		_ = s.talk.Answer(id, agent.Answer{Decision: "deny"})
	}
	c.asks = nil
}

func (s *session) close(done func()) {
	s.whenOver(done)
	if s.over || s.closing {
		return
	}
	s.closing = true
	if s.leaving {
		return // it is being ended already
	}
	s.dropQueue()
	if s.opening != nil {
		s.opening(problem(cancelled, "the session was closed"))
		s.opening = nil
	}
	for _, a := range slices.Clone(s.asks) {
		s.cancelAsk(a)
	}
	if s.working {
		s.stopJob()
	}
	s.whenFree(func() {
		s.cancelling = &cancelling{since: time.Now()}
		s.stopAgent(10*time.Second, func() {
			s.live = false
			s.quit()
		})
	})
}

func (s *session) cancelAsk(a *ask) {
	if s.cancelling == nil {
		s.cancelling = &cancelling{since: time.Now()}
	}
	s.dropAsk(a)
}

// drop is not close: work goes on without a client, and can be taken up again.
func (s *session) drop() {
	if s.over || s.closing || s.leaving {
		return // it ends by itself
	}
	s.live, s.leaving, s.opening = false, true, nil
	for _, p := range s.queue {
		p.done = nil
	}
	s.queue = nil
	if s.working {
		s.stopJob()
	}
	s.whenFree(func() {
		if s.phase == awake {
			if s.unread || s.host.Held() || s.hub.Keep > 0 && (!s.quiet() || s.background > 0 || len(s.asks) > 0) {
				log.Printf("session %s: the agent goes on without a client", s.id)
				s.quit()
				return
			}
		}
		s.stopAgent(3*time.Second, s.quit)
	})
}
