package thread

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/pksorensen/vibecast/internal/agent"
	"github.com/pksorensen/vibecast/internal/session"
)

// Why a worker ends the agent. Kept in state.Stopping.
const (
	stopSleep      = "sleep"
	stopRelease    = "release"
	stopLogin      = "login"
	stopSuperseded = "superseded"
	stopWrongTalk  = "wrong-session"
	stopBlocked    = "blocked"
)

// tokenFile keeps a wake's token until the server has all its events.
const tokenFile = "token"

const (
	tickEvery  = 150 * time.Millisecond
	closeGrace = 20 * time.Second // from asking the agent to end to killing it
	longText   = 60_000           // bytes; longer messages are given as a file
)

// delivery is something to tell the agent.
type delivery struct {
	key, text string
	item      handled
}

// worker is one thread's wake. Everything but the uploader, the lease and the inbox runs in one
// goroutine, and only that one touches the state.
type worker struct {
	spec    *Spec
	dir     threadDir
	gen     string
	t       timing
	adapter agent.ThreadAdapter
	c       *client
	j       *journal
	st      *state
	term    tmux
	talk    agent.Session
	proc    agentProcess

	events  []wireEvent // not written yet
	waiting []delivery
	notNow  time.Time // no delivery before this
	heldAt  time.Time
	killAt  time.Time
	started time.Time
	esc     time.Time // when Escape was sent
	gone    map[string]time.Time

	refusing bool // the policy file has remote input switched off
}

func newWorker(s *Spec, dir threadDir, generation int, a agent.ThreadAdapter, c *client, t timing) (*worker, error) {
	gen := dir.gen(generation)
	j, st, err := openJournal(gen, generation, c)
	if err != nil {
		return nil, err
	}
	w := &worker{spec: s, dir: dir, gen: gen, t: t, adapter: a, c: c, j: j, st: st, term: tmux{dir}, gone: map[string]time.Time{}}
	w.talk = a.Attach(agent.Runtime{Pane: w.term, Spool: filepath.Join(gen, "hooks.jsonl"), Requests: dir.requests()})
	_ = agent.ReadJSON(filepath.Join(gen, "agent.json"), &w.proc)
	return w, nil
}

// Run is `thread run --spec FILE`.
func Run(specPath string) int {
	log.SetFlags(log.LstdFlags | log.LUTC)
	s, err := LoadSpec(specPath)
	if err != nil {
		log.Print(err)
		return ExitOther
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		// The agent stays. A new worker with the same specification goes on.
		sig := <-signals
		log.Printf("%v: leaving the agent as it is", sig)
		os.Exit(128 + int(sig.(syscall.Signal)))
	}()
	code, err := run(ctx, s, timings())
	if err != nil {
		log.Print(err)
	}
	return code
}

func run(ctx context.Context, s *Spec, t timing) (int, error) {
	a, err := agent.ThreadFor(agent.Kind(s.AgentKind))
	if err != nil {
		return ExitOther, err
	}
	dir, err := openThreadDir(s.StateDir, s.ThreadID, s.Generation)
	if err != nil {
		return ExitOther, err
	}
	all := dir.generations()
	if all[len(all)-1] > s.Generation {
		return ExitSuperseded, errors.New("a newer wake has been here")
	}
	lock, err := takeOver(dir, s.Generation)
	if err != nil {
		return ExitOther, err
	}
	defer lock.Close()
	if err := agent.WriteJSON(dir.worker(), workerFile{s.Generation, agent.FindProcess(os.Getpid()), s.AgentKind, s.Folder}); err != nil {
		return ExitOther, err
	}
	rememberState(s)

	c := newClient(s, t.refused)
	w, err := newWorker(s, dir, s.Generation, a, c, t)
	if err != nil {
		return ExitOther, err
	}
	if err := agent.WriteFile(filepath.Join(w.gen, tokenFile), []byte(s.Token)); err != nil {
		return ExitOther, err
	}
	uploads, stopUploads := context.WithCancel(ctx)
	defer stopUploads()

	// Finish what earlier wakes left: an agent, a verdict on their messages, unsent events.
	var old []*worker
	for _, n := range all[:len(all)-1] {
		// A token only speaks for its own generation, also for events that come late.
		then := *s
		token, _ := os.ReadFile(filepath.Join(dir.gen(n), tokenFile))
		then.Token = string(token)
		o, err := newWorker(&then, dir, n, a, newClient(&then, t.refused), t)
		if err != nil {
			return ExitOther, err
		}
		if n == all[len(all)-2] {
			if err := o.closeLeftover(); err != nil {
				return ExitOther, err
			}
			if !w.st.Launched {
				w.inherit(o.st)
			}
		}
		if o.j.out.empty() || len(token) == 0 {
			_ = os.Remove(filepath.Join(o.gen, tokenFile))
			if len(all)-1 > 5 && n < all[len(all)-5] {
				_ = os.RemoveAll(dir.gen(n))
			}
			continue
		}
		old = append(old, o)
	}
	go func() {
		for _, o := range old {
			o.j.out.run(uploads, true)
			if o.j.out.empty() {
				_ = os.Remove(filepath.Join(o.gen, tokenFile))
			}
		}
	}()
	go w.j.out.run(uploads, false)

	if w.st.Exit == nil {
		if code, err := w.begin(ctx); err != nil || code >= 0 {
			if err == nil {
				w.flush(ctx, old)
			}
			return max(code, ExitOther), err
		}
		leases, stopLeases := context.WithCancel(ctx)
		go w.keepLease(leases, w.st.AwakeSince)
		err := w.loop(ctx)
		stopLeases() // from here on the events tell what happened
		if err != nil {
			return ExitOther, err
		}
	}
	w.flush(ctx, old)
	return *w.st.Exit, nil
}

type workerFile struct {
	Generation int           `json:"generation"`
	Process    agent.Process `json:"process"`
	AgentKind  string        `json:"agentKind"`
	Folder     string        `json:"folder"`
}

// takeOver makes this process the thread's only worker. A worker of an older wake is stopped.
func takeOver(dir threadDir, generation int) (*os.File, error) {
	lock, err := lockFile(dir.path("worker.lock"), 0)
	if err == nil {
		return lock, nil
	}
	var other workerFile
	if agent.ReadJSON(dir.worker(), &other) != nil || other.Generation >= generation || !other.Process.Alive() {
		return nil, errors.New("the thread already has a worker")
	}
	_ = syscall.Kill(other.Process.Pid, syscall.SIGTERM)
	if lock, err = lockFile(dir.path("worker.lock"), 5*time.Second); err != nil && other.Process.Alive() {
		_ = syscall.Kill(other.Process.Pid, syscall.SIGKILL)
		lock, err = lockFile(dir.path("worker.lock"), 5*time.Second)
	}
	return lock, err
}

// rememberState lets `thread attach ID` find the state folder.
func rememberState(s *Spec) {
	dir := filepath.Join(session.VibecastDir(), "threads")
	if err := os.MkdirAll(dir, 0o700); err == nil {
		err = agent.WriteFile(filepath.Join(dir, s.ThreadID), []byte(s.StateDir))
		if err != nil {
			log.Printf("thread attach will need --state: %v", err)
		}
	}
}

// ── State ────────────────────────────────────────────────────────────────────

func (w *worker) emit(kind string, at time.Time, data map[string]any) {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	w.st.HostSeq++
	w.events = append(w.events, wireEvent{HostSeq: w.st.HostSeq, At: at, Type: kind, Data: bound(data)})
}

func (w *worker) save() error {
	err := w.j.write(w.st, w.events)
	w.events = nil
	if err != nil {
		return fmt.Errorf("the state folder cannot be written: %w", err)
	}
	return nil
}

// settle records how an inbox item ended and tells the server.
func (w *worker) settle(key string, h handled, p phase, result, reason string) {
	h.Phase, h.Result, h.Reason, h.Old, h.At = p, result, reason, false, time.Now().UTC()
	w.st.Items[key] = &h
	data := map[string]any{}
	if reason != "" {
		data["reason"] = reason
	}
	if h.Kind == "message" {
		data["messageId"] = h.ID
		if result == "accepted" {
			data["evidence"] = "conversation"
		}
		w.emit("message."+result, time.Time{}, data)
		return
	}
	if p == uncertain {
		result = "failed"
	}
	data["itemId"], data["result"] = h.ID, result
	w.emit("inbox.ack", time.Time{}, data)
}

func (w *worker) accept(key string) {
	h := w.st.Items[key]
	if h == nil || h.Phase == done {
		return
	}
	if h.Kind == "message" {
		w.settle(key, *h, done, "accepted", "")
	} else {
		w.settle(key, *h, done, "done", "")
	}
}

// inherit carries verdicts to the next wake. The receipts may have reached the server too late
// to count, and then it hands out the items again.
func (w *worker) inherit(old *state) {
	for k, h := range old.Items {
		if h.Phase == uncertain || (h.Phase == done && h.Kind != "message") {
			c := *h
			c.Old = true
			w.st.Items[k] = &c
		}
	}
}

// ── Start ────────────────────────────────────────────────────────────────────

// talks is the thread's record of its conversations. The server's copy can be behind: the person
// may have started a new one at the terminal just before the machine lost its network.
type talks struct {
	IDs   []string `json:"ids"`
	Begun bool     `json:"begun"` // the newest one has at least one message
}

func (w *worker) talks() talks {
	var t talks
	_ = agent.ReadJSON(w.dir.path("sessions.json"), &t)
	return t
}

func (w *worker) saveTalk(id string, begun bool) error {
	t := w.talks()
	last := len(t.IDs) - 1
	if last >= 0 && t.IDs[last] == id {
		if t.Begun || !begun {
			return nil
		}
		t.Begun = true
	} else {
		t.IDs, t.Begun = append(t.IDs, id), begun
	}
	return agent.WriteJSON(w.dir.path("sessions.json"), t)
}

// begin gets an agent running, or finds the one that is. A code >= 0 ends the worker.
func (w *worker) begin(ctx context.Context) (int, error) {
	if w.st.Launched {
		if err := w.findAgent(); err != nil {
			return ExitOther, err
		}
		if w.st.Launched {
			log.Printf("going on with the running agent, session %s", w.st.SessionID)
			lock, err := w.lockTalk(w.st.SessionID)
			if err != nil {
				return ExitInUse, err
			}
			_ = lock // held until the process ends
			w.started = time.Now()
			w.recoverCommands()
			return -1, nil
		}
	}

	bin, err := exec.LookPath(w.adapter.BinaryName())
	if err != nil {
		return ExitOther, fmt.Errorf("%s is not installed: %w", w.adapter.BinaryName(), err)
	}
	check, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ready, err := w.adapter.Preflight(check, bin)
	if err != nil {
		return ExitOther, err
	}
	w.st.Version = ready.Version
	if !ready.Ready {
		w.emit("login.required", time.Time{}, map[string]any{"agentKind": w.spec.AgentKind, "reason": ready.Reason})
		return ExitLogin, w.save()
	}

	id, resume, err := w.pickTalk()
	if err != nil {
		return ExitNoSession, err
	}
	if _, err := w.lockTalk(id); err != nil {
		return ExitInUse, err
	}
	if pid := w.adapter.OpenBy(id); pid != 0 {
		return ExitInUse, fmt.Errorf("session %s is open in process %d", id, pid)
	}
	w.st.SessionID, w.st.Resumed = id, resume
	w.st.Cursor = agent.Cursor{Session: id}
	if resume {
		if w.st.Cursor.File, err = w.adapter.SessionFile(id); err != nil {
			return ExitOther, err
		}
		st, err := os.Stat(w.st.Cursor.File)
		if err != nil {
			return ExitOther, err
		}
		w.st.Cursor.Offset = st.Size()
	}
	if err := w.saveTalk(id, resume); err != nil {
		return ExitOther, err
	}

	if err := w.firstInbox(ctx); err != nil {
		if w.c.superseded() {
			return ExitSuperseded, err
		}
		return ExitOther, err
	}
	return w.launch(bin)
}

var talkLocks []*os.File // held until the process ends

func (w *worker) lockTalk(id string) (*os.File, error) {
	f, err := lockFile(filepath.Join(w.spec.StateDir, "locks", id), 0)
	if err != nil {
		return nil, fmt.Errorf("session %s belongs to another thread's worker", id)
	}
	talkLocks = append(talkLocks, f)
	return f, nil
}

// pickTalk decides which conversation to resume. An id nobody can find is an error, and never
// the latest conversation or a new one.
func (w *worker) pickTalk() (id string, resume bool, err error) {
	t := w.talks()
	id = w.spec.AgentSessionID
	known := id == "" || slices.Contains(t.IDs, id)
	if known && len(t.IDs) > 0 {
		id = t.IDs[len(t.IDs)-1]
	}
	if id == "" {
		return w.adapter.NewSessionID(), false, nil
	}
	file, err := w.adapter.SessionFile(id)
	if err != nil {
		return "", false, err
	}
	if file != "" {
		return id, true, nil
	}
	if known && !t.Begun {
		return id, false, nil // it was started and never said anything
	}
	return "", false, fmt.Errorf("%w: %s", agent.ErrSessionNotFound, id)
}

// firstInbox waits for the server, because the first message goes in with the launch.
func (w *worker) firstInbox(ctx context.Context) error {
	delay := 250 * time.Millisecond
	for {
		items, err := w.c.inbox(ctx, w.spec.Generation, 0)
		if err == nil {
			w.receive(items)
			return nil
		}
		log.Printf("inbox: %v", err)
		if w.c.superseded() {
			return errors.New("the server has moved on to another wake")
		}
		if !sleepCtx(ctx, delay) {
			return ctx.Err()
		}
		delay = min(delay*2, 5*time.Second)
	}
}

func (w *worker) launch(bin string) (int, error) {
	self, err := os.Executable()
	if err != nil {
		return ExitOther, err
	}
	in := agent.ThreadLaunch{
		Folder: w.spec.Folder, Dir: w.gen, Files: w.dir.files(),
		Hook: "'" + strings.ReplaceAll(self, "'", `'\''`) + "' thread hook", HookLimit: w.t.hookLimit() + time.Minute,
		SessionID: w.st.SessionID, Resume: w.st.Resumed,
		Model: w.spec.Model, Effort: w.spec.Effort, Auto: w.spec.PermissionPolicy == "auto",
	}
	if len(w.waiting) > 0 {
		first := w.waiting[0]
		w.waiting = w.waiting[1:]
		in.Prompt = first.text
		first.item.Phase, first.item.At = typing, time.Now().UTC()
		w.st.Items[first.key] = &first.item
	}
	argv, err := w.adapter.Plan(bin, in)
	if errors.Is(err, agent.ErrSessionNotFound) {
		return ExitNoSession, err
	} else if err != nil {
		return ExitOther, err
	}
	w.st.Launched, w.st.AwakeSince = true, time.Now().UTC()
	w.st.LastTurn = w.st.AwakeSince
	if err := w.save(); err != nil {
		return ExitOther, err
	}
	w.term.kill() // a dead pane from an earlier wake
	env := append(w.adapter.Environ(agentEnviron(os.Environ(), w.spec.Token)),
		"VIBECAST_THREAD_ID="+w.spec.ThreadID,
		fmt.Sprintf("VIBECAST_THREAD_GENERATION=%d", w.spec.Generation),
		"VIBECAST_THREAD_DIR="+string(w.dir),
		"VIBECAST_THREAD_AGENT="+w.spec.AgentKind,
		"VIBECAST_THREAD_HOOK_LIMIT="+w.t.hookLimit().String(),
		"VIBECAST_HOME="+w.dir.home())
	if err := w.term.start(w.gen, launch{Argv: argv, Env: env, Dir: w.spec.Folder}); err != nil {
		return ExitOther, err
	}
	w.started = time.Now()
	return -1, nil
}

// agentEnviron removes what belongs to vibecast, the runner and the platform. The agent keeps
// the user's own environment, which its tools and its sign-in depend on.
func agentEnviron(env []string, token string) []string {
	var out []string
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		own := slices.Contains([]string{"TMUX", "TMUX_PANE", "TERM", "BROADCAST_ID", "SESSION_ID"}, name)
		for _, p := range []string{"VIBECAST_", "AGENTICS_", "PKS_", "ACTIONS_"} {
			own = own || strings.HasPrefix(name, p)
		}
		if own || strings.Contains(value, token) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "TERM=tmux-256color")
}

// findAgent finds out what became of an agent that another worker launched. It clears Launched
// when the launch never happened.
func (w *worker) findAgent() error {
	if w.appears(5*time.Second) || !w.takeBack() {
		return nil
	}
	// Nothing was started, so the message that was to go with it is still to be delivered.
	w.st.Launched = false
	for k, h := range w.st.Items {
		if h.Phase == typing {
			delete(w.st.Items, k)
		}
	}
	return w.save()
}

// appears waits for a sign that the agent was started.
func (w *worker) appears(within time.Duration) bool {
	for end := time.Now().Add(within); ; time.Sleep(50 * time.Millisecond) {
		if agent.ReadJSON(filepath.Join(w.gen, "agent.json"), &w.proc) == nil {
			return true
		}
		if _, err := os.Stat(filepath.Join(w.gen, "exit.json")); err == nil {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}

// takeBack undoes a launch that has shown nothing yet. When it returns true, no agent runs and
// none can start any more. The one who removes launch.json decides: `thread exec` starts nothing
// without it.
func (w *worker) takeBack() bool {
	if w.appears(0) {
		return false
	}
	if os.Remove(filepath.Join(w.gen, "launch.json")) != nil && w.appears(5*time.Second) {
		return false // it was just starting
	}
	w.term.kill()
	return !w.appears(500 * time.Millisecond)
}

// recoverCommands answers for a command that a killed worker was in the middle of.
func (w *worker) recoverCommands() {
	for k, h := range w.st.Items {
		if h.Kind == "command" && h.Phase == typing {
			w.settle(k, *h, done, "failed", "vibecast was restarted")
		}
	}
}

// ── Running ──────────────────────────────────────────────────────────────────

func (w *worker) loop(ctx context.Context) error {
	loopCtx, stop := context.WithCancel(ctx)
	defer stop()
	inbox := make(chan []inboxItem)
	go w.pollInbox(loopCtx, inbox)
	tick := time.NewTicker(tickEvery)
	defer tick.Stop()
	for {
		if err := w.readEvents(); err != nil {
			return err
		}
		if exit, ended := w.agentEnded(); ended {
			return w.finish(exit)
		}
		w.checkRequests()
		w.checkTyped()
		w.checkTerminal()
		if err := w.save(); err != nil {
			return err
		}
		if err := w.deliver(ctx); err != nil {
			return err
		}
		w.checkStop(ctx)
		if err := w.save(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.c.gone:
			if w.st.Stopping == "" {
				log.Print("the server has moved on to another wake")
				w.stop(stopSuperseded)
			}
			<-tick.C
		case items := <-inbox:
			w.receive(items)
		case <-tick.C:
		}
	}
}

func (w *worker) readEvents() error {
	for {
		events, cursor, err := w.talk.Events(w.st.Cursor)
		if err != nil {
			log.Printf("reading what the agent did: %v", err)
			return nil
		}
		for _, e := range events {
			w.on(e)
		}
		same := cursor == w.st.Cursor
		w.st.Cursor = cursor
		if err := w.save(); err != nil {
			return err
		}
		if same || len(events) == 0 {
			return nil
		}
	}
}

func (w *worker) on(e agent.Event) {
	switch e.Type {
	case agent.EventSession:
		w.onSession(e)
	case agent.EventSubmitted:
		for _, k := range e.Keys {
			if h := w.st.Items[k]; h != nil && h.Phase == typing {
				h.Phase, h.At = submitted, time.Now().UTC()
				if h.Kind == "message" {
					w.emit("message.submitted", e.At, map[string]any{"messageId": h.ID, "evidence": "hook"})
				}
			}
		}
	case agent.EventAccepted:
		for _, k := range e.Keys {
			w.accept(k)
		}
		w.begun()
	case agent.EventTurn:
		w.beginTurn(e)
	case agent.EventTurnEnded:
		w.endTurn(e)
	case agent.EventText:
		w.begun()
		w.emit("output.text", e.At, map[string]any{"turnId": e.TurnID, "text": e.Text})
	case agent.EventToolStarted:
		w.emit("tool.started", e.At, map[string]any{"turnId": e.TurnID, "toolId": e.Tool.ID, "class": e.Tool.Class, "name": e.Tool.Name, "summary": e.Tool.Summary})
	case agent.EventToolEnded:
		w.emit("tool.ended", e.At, map[string]any{"turnId": e.TurnID, "toolId": e.Tool.ID, "class": e.Tool.Class, "name": e.Tool.Name, "summary": e.Tool.Summary, "ok": e.Tool.OK})
	case agent.EventRequest:
		r := e.Request
		w.st.Requests = append(w.st.Requests, r.ID)
		data := map[string]any{"requestId": r.ID, "kind": r.Kind, "title": r.Title, "detail": r.Detail}
		if r.Options != nil {
			data["options"] = r.Options
		}
		w.emit("request.opened", e.At, data)
	case agent.EventBackground:
		if e.Count != w.st.Background {
			w.st.Background = e.Count
			w.emit("background.changed", e.At, map[string]any{"count": e.Count})
		}
	case agent.EventLogin:
		w.emit("login.required", e.At, map[string]any{"agentKind": w.spec.AgentKind, "reason": e.Reason})
		w.stop(stopLogin)
	}
}

func (w *worker) onSession(e agent.Event) {
	if !w.st.Ready {
		if e.Session != w.st.SessionID {
			log.Printf("asked for session %s and got %s", w.st.SessionID, e.Session)
			w.stop(stopWrongTalk)
			return
		}
		w.st.Ready = true
		w.started = time.Now()
		w.emit("agent.ready", e.At, map[string]any{
			"agentKind": w.spec.AgentKind, "agentVersion": w.st.Version, "agentSessionId": e.Session, "resumed": w.st.Resumed,
		})
		return
	}
	if e.Session == w.st.SessionID {
		return
	}
	w.emit("agent.session_changed", e.At, map[string]any{"from": w.st.SessionID, "to": e.Session, "reason": e.Reason})
	w.st.SessionID = e.Session
	if err := w.saveTalk(e.Session, false); err != nil {
		log.Printf("the new session is not remembered: %v", err)
	}
	if _, err := w.lockTalk(e.Session); err != nil {
		log.Print(err)
	}
}

func (w *worker) begun() {
	if err := w.saveTalk(w.st.SessionID, true); err != nil {
		log.Print(err)
	}
}

func (w *worker) beginTurn(e agent.Event) {
	if e.TurnID == "" || e.TurnID == w.st.Turn || slices.Contains(w.st.Ended, e.TurnID) {
		return
	}
	if w.st.Turn != "" {
		w.endTurn(agent.Event{At: e.At, TurnID: w.st.Turn, Outcome: "interrupted", Reason: "the agent did not say how it ended"})
	}
	w.st.Turn = e.TurnID
	origin := e.Origin
	if origin == "" {
		origin = "schedule"
	}
	w.emit("turn.started", e.At, map[string]any{"turnId": e.TurnID, "origin": origin})
}

func (w *worker) endTurn(e agent.Event) {
	id := e.TurnID
	if id == "" {
		id = w.st.Turn
	}
	if id == "" || slices.Contains(w.st.Ended, id) {
		return
	}
	if id == w.st.Turn {
		w.st.Turn = ""
	}
	if w.st.Ended = append(w.st.Ended, id); len(w.st.Ended) > 20 {
		w.st.Ended = w.st.Ended[1:]
	}
	w.st.LastTurn = time.Now().UTC()
	data := map[string]any{"turnId": id, "outcome": e.Outcome}
	if e.Text != "" {
		data["text"] = e.Text
	}
	if e.Reason != "" {
		data["error"] = e.Reason
	}
	w.emit("turn.ended", e.At, data)
	for k, h := range w.st.Items {
		if h.Kind != "command" || h.Phase != typing {
			continue
		}
		if e.Outcome == "interrupted" {
			w.settle(k, *h, done, "done", "")
		} else {
			w.settle(k, *h, done, "failed", "the turn ended by itself")
		}
	}
}

// checkRequests closes requests that were answered, here or at the terminal, and gives up
// waiting when the time is over. Giving up is no answer: the request stays open.
func (w *worker) checkRequests() {
	for _, id := range slices.Clone(w.st.Requests) {
		r, err := agent.ReadRequest(w.dir.requests(), id)
		if err != nil {
			log.Printf("request %s: %v", id, err)
			w.closeRequest(id, "unknown")
			continue
		}
		end := agent.RequestEnd(w.dir.requests(), id)
		if end == "" && !r.Hook.Alive() {
			// The agent stops the hook when somebody answers at the terminal. If the agent is
			// going down, this is not an answer; give it time to show.
			if w.gone[id].IsZero() {
				w.gone[id] = time.Now()
			}
			if time.Since(w.gone[id]) < 2*time.Second || w.st.Stopping != "" {
				continue
			}
			if end, err = agent.CloseRequest(w.dir.requests(), id, agent.ClosedTerminal); err != nil {
				log.Print(err)
				continue
			}
		}
		switch end {
		case "":
			if w.st.Stopping == "" && !w.st.Held && time.Since(r.OpenedAt) >= w.t.requestWait {
				log.Printf("request %s got no answer in %v", id, w.t.requestWait)
				w.stop(stopSleep)
			}
		case agent.ClosedExpired: // only the dialog at the terminal is left
			if w.st.Turn == "" {
				w.closeRequest(id, agent.ClosedTerminal)
			} else if w.st.Stopping == "" && !w.st.Held {
				w.stop(stopSleep)
			}
		default:
			w.closeRequest(id, end)
		}
	}
}

func (w *worker) closeRequest(id, by string) {
	w.st.Requests = slices.DeleteFunc(w.st.Requests, func(r string) bool { return r == id })
	delete(w.gone, id)
	w.emit("request.resolved", time.Time{}, map[string]any{"requestId": id, "by": by})
	key := "answer." + id
	if h := w.st.Items[key]; h != nil && h.Phase == typing {
		if by == agent.ClosedWeb {
			w.settle(key, *h, done, "done", "")
		} else {
			w.settle(key, *h, done, "refused", "it was answered at the terminal first")
		}
	}
}

// checkTyped follows up on messages the agent has given no sign of.
func (w *worker) checkTyped() {
	for k, h := range w.st.Items {
		if h.Kind == "command" {
			if h.Phase == typing && time.Since(h.At) > 10*time.Second {
				w.settle(k, *h, done, "failed", "the agent did not stop")
			}
			continue
		}
		if !w.st.Ready {
			continue
		}
		if h.Kind == "answer" && slices.Contains(w.st.Requests, h.ID) {
			continue // given to the hook, not typed
		}
		since := h.At
		if w.started.After(since) {
			since = w.started
		}
		switch {
		case h.Phase == typing && !h.Nudged && time.Since(since) > w.t.submit/20:
			h.Nudged = true
			if !w.term.Held() { // Enter would send what the person is typing
				_ = w.talk.Nudge()
			}
		case h.Phase == typing && time.Since(since) > w.t.submit:
			w.settle(k, *h, uncertain, "uncertain", "the agent did not confirm the message")
		case h.Phase == submitted && w.st.Turn == "" && time.Since(w.st.LastTurn) > w.t.submit && time.Since(since) > w.t.submit:
			w.settle(k, *h, uncertain, "uncertain", "the message is not in the conversation")
		}
	}
}

func (w *worker) checkTerminal() {
	if time.Since(w.heldAt) < time.Second {
		return
	}
	w.heldAt = time.Now()
	held := w.term.Held()
	if held == w.st.Held {
		return
	}
	w.st.Held = held
	if held {
		w.emit("terminal.held", time.Time{}, nil)
	} else {
		w.st.LastTurn = time.Now().UTC() // the ten minutes start when the person leaves
		w.emit("terminal.released", time.Time{}, nil)
	}
}

// checkStop decides whether the wake is over.
func (w *worker) checkStop(ctx context.Context) {
	if !w.killAt.IsZero() && time.Now().After(w.killAt) && w.proc.Agent.Alive() {
		log.Print("the agent did not end by itself")
		_ = syscall.Kill(w.proc.Agent.Pid, syscall.SIGKILL)
		w.killAt = time.Time{}
		return
	}
	if w.st.Stopping != "" {
		if w.killAt.IsZero() {
			w.stop(w.st.Stopping) // a killed worker had just decided this
		}
		return
	}
	if _, err := os.Stat(w.dir.path("release.json")); err == nil {
		w.stop(stopRelease)
		return
	}
	if !w.st.Ready {
		if time.Since(w.started) < 3*time.Second {
			return
		}
		if why := w.talk.Blocked(); why != "" {
			log.Print(why)
			w.stop(stopBlocked)
		} else if time.Since(w.started) > w.t.ready && w.proc.Agent.Pid != 0 { // see agentEnded for the other case
			screen, _ := w.term.Capture()
			log.Printf("the agent did not start in %v. Its screen:\n%s", w.t.ready, screen)
			w.stop(stopBlocked)
		}
		return
	}
	if w.busy() == "" && len(w.waiting) == 0 && time.Since(w.st.LastTurn) >= w.t.idle {
		// Something may have come in this moment. It costs less now than as a new wake.
		last, cancel := context.WithTimeout(ctx, 5*time.Second)
		items, err := w.c.inbox(last, w.spec.Generation, 0)
		cancel()
		if err == nil {
			w.receive(items)
		}
		if w.st.Stopping == "" && w.busy() == "" && len(w.waiting) == 0 {
			w.stop(stopSleep)
		}
	}
}

// busy says why the thread may not sleep, or "".
func (w *worker) busy() string {
	for _, h := range w.st.Items {
		if h.Phase == typing || h.Phase == submitted {
			return "a message is on its way"
		}
	}
	switch {
	case w.st.Turn != "":
		return "the agent is working"
	case w.st.Background > 0:
		return "the agent has background work"
	case w.st.Held:
		return "a person is at the terminal"
	}
	return ""
}

func (w *worker) stop(why string) {
	w.st.Stopping = why
	if err := w.save(); err != nil {
		log.Print(err)
	}
	if w.proc.Agent.Alive() {
		_ = syscall.Kill(w.proc.Agent.Pid, syscall.SIGTERM)
	}
	w.killAt = time.Now().Add(closeGrace)
}

// ── The end ──────────────────────────────────────────────────────────────────

func (w *worker) agentEnded() (agentExit, bool) {
	if w.proc.Agent.Pid == 0 {
		_ = agent.ReadJSON(filepath.Join(w.gen, "agent.json"), &w.proc)
	}
	var e agentExit
	if agent.ReadJSON(filepath.Join(w.gen, "exit.json"), &e) == nil {
		return e, true
	}
	if w.proc.Agent.Pid == 0 {
		// On a busy machine it can take long to appear. Nobody waits for it when the wake is over.
		if (time.Since(w.started) > w.t.ready || w.st.Stopping != "") && w.takeBack() {
			return agentExit{Code: 127}, true // tmux or the small parent never got going
		}
		return e, false
	}
	if w.proc.Agent.Alive() || w.proc.Parent.Alive() {
		return e, false
	}
	// Both are gone. The parent may have been a moment from writing the file.
	time.Sleep(200 * time.Millisecond)
	if agent.ReadJSON(filepath.Join(w.gen, "exit.json"), &e) == nil {
		return e, true
	}
	return agentExit{Code: -1, Signal: "unknown"}, true
}

// finish writes the verdict of a wake whose agent is confirmed gone.
func (w *worker) finish(exit agentExit) error {
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(tickEvery) {
		if err := w.readEvents(); err != nil {
			return err
		}
	}
	for _, id := range w.st.Requests {
		end, err := agent.CloseRequest(w.dir.requests(), id, agent.ClosedExpired)
		if err != nil {
			log.Print(err)
		}
		if end == agent.ClosedWeb {
			w.closeRequest(id, end)
		}
		// Otherwise it stays open for the person, and an answer comes back as text.
	}
	w.st.Requests = nil

	var open []string
	for k, h := range w.st.Items {
		if h.Kind != "command" && (h.Phase == typing || h.Phase == submitted || h.Phase == uncertain) {
			open = append(open, k)
		}
	}
	slices.Sort(open)
	absent := []string{}
	for k, p := range agent.Lookup(w.adapter, w.st.Cursor, open) {
		if p == agent.Present {
			w.accept(k)
		} else if p == agent.Absent && w.st.Items[k].Phase != uncertain {
			if w.st.Items[k].Kind == "message" {
				absent = append(absent, w.st.Items[k].ID)
			}
			delete(w.st.Items, k)
		}
	}
	for _, k := range open {
		if h := w.st.Items[k]; h != nil && (h.Phase == typing || h.Phase == submitted) {
			w.settle(k, *h, uncertain, "uncertain", "the agent ended before it was certain")
		}
	}
	for k, h := range w.st.Items {
		if h.Kind == "command" && h.Phase == typing {
			w.settle(k, *h, done, "failed", "the agent ended")
		}
	}
	if w.st.Turn != "" {
		w.endTurn(agent.Event{TurnID: w.st.Turn, Outcome: "interrupted", Reason: "the agent ended"})
	}
	if w.st.Held {
		w.st.Held = false
		w.emit("terminal.released", time.Time{}, nil)
	}

	code, reason := ExitCrashed, "crashed"
	switch w.st.Stopping {
	case stopSleep:
		code, reason = ExitSlept, "slept"
	case stopRelease:
		code, reason = ExitSlept, "stopped"
	case stopLogin:
		code, reason = ExitLogin, "stopped"
	case stopSuperseded:
		code, reason = ExitSuperseded, "stopped"
	case stopWrongTalk:
		code, reason = ExitNoSession, "stopped"
	case stopBlocked:
		code, reason = ExitOther, "stopped"
	case "":
		if exit.Code == 0 && exit.Signal == "" && w.st.Ready {
			code, reason = ExitSlept, "stopped" // the person ended it at the terminal
		}
	}
	data := map[string]any{"code": exit.Code, "clean": reason != "crashed", "reason": reason}
	if len(absent) > 0 {
		slices.Sort(absent)
		data["absent"] = absent
	}
	w.emit("agent.exited", time.Time{}, data)
	w.st.Exit = &code
	if err := w.save(); err != nil {
		return err
	}
	if !w.st.Ready {
		if screen, err := w.term.Capture(); err == nil {
			log.Printf("the agent ended before it was ready. Its screen:\n%s", strings.TrimSpace(screen))
		}
	}
	w.term.kill()
	_ = os.Remove(w.dir.path("release.json"))
	log.Printf("the agent ended (code %d %s): %s", exit.Code, exit.Signal, reason)
	return nil
}

// closeLeftover ends an earlier wake that never got to say how it ended.
func (w *worker) closeLeftover() error {
	if !w.st.Launched || w.st.Exit != nil {
		return nil
	}
	if err := w.findAgent(); err != nil {
		return err
	}
	if !w.st.Launched {
		return nil
	}
	if w.proc.Agent.Alive() {
		w.st.Stopping = stopSuperseded
		_ = syscall.Kill(w.proc.Agent.Pid, syscall.SIGTERM)
		for end := time.Now().Add(closeGrace); w.proc.Agent.Alive(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				_ = syscall.Kill(w.proc.Agent.Pid, syscall.SIGKILL)
			}
		}
	}
	for end := time.Now().Add(5 * time.Second); w.proc.Parent.Alive() && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
	}
	exit, ended := w.agentEnded()
	if !ended {
		return errors.New("the agent of an earlier wake does not end")
	}
	return w.finish(exit)
}

// flush waits until the server has every event. Without them nobody knows how the wake ended.
func (w *worker) flush(ctx context.Context, old []*worker) {
	for end := time.Now().Add(w.t.flush); time.Now().Before(end); {
		left := !w.j.out.empty()
		for _, o := range old {
			left = left || !o.j.out.empty()
		}
		// Once the thread has moved on, the server may not listen. The next wake sends what is left.
		if !left {
			_ = os.Remove(filepath.Join(w.gen, tokenFile))
			return
		}
		if (w.c.superseded() && time.Until(end) < w.t.flush-5*time.Second) || !sleepCtx(ctx, 50*time.Millisecond) {
			return
		}
	}
	log.Print("some events did not reach the server; the next wake sends them")
}

func (w *worker) keepLease(ctx context.Context, since time.Time) {
	for {
		// The worker stops with the agent, and says so with an event.
		if err := w.c.lease(ctx, w.spec.Generation, true, since); err != nil && ctx.Err() == nil {
			log.Printf("lease: %v", err)
		}
		if !sleepCtx(ctx, w.t.lease) {
			return
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
