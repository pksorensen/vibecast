package thread

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/pksorensen/vibecast/internal/agent"
)

// Host is one session's folder and the agent that runs in its terminal. `vibecast thread` and
// `vibecast acp` share it. A thread has one agent per process; an ACP session can start several
// after one another, each in a generation folder of its own, all under the same worker.lock.
type Host struct {
	dir     threadDir
	gen     string
	number  int
	term    tmux
	proc    agentProcess
	started time.Time
	t       timing

	lock         *os.File
	kind, folder string
}

// InUse means that another living process owns the session.
type InUse struct{ Pid int }

func (e InUse) Error() string {
	return fmt.Sprintf("the session is in use by process %d", e.Pid)
}

// OpenHost makes the session's folder when it is missing. It owns nothing yet.
func OpenHost(state, id string) (*Host, error) {
	dir, err := openThreadDir(state, id, 0)
	if err != nil {
		return nil, err
	}
	return &Host{dir: dir, term: tmux{dir}, t: timings()}, nil
}

// FindHost looks at a session's folder without changing it.
func FindHost(state, id string) (*Host, error) {
	dir := threadDir(filepath.Join(state, id))
	if _, err := os.Stat(string(dir)); err != nil {
		return nil, err
	}
	h := &Host{dir: dir, term: tmux{dir}, t: timings()}
	if n := dir.launched(); n > 0 {
		h.use(n)
		_ = agent.ReadJSON(filepath.Join(h.gen, "agent.json"), &h.proc)
	}
	return h, nil
}

func (h *Host) Path(name string) string { return h.dir.path(name) }

// Gen is the folder of the newest launch, and "" before the first.
func (h *Host) Gen() string { return h.gen }

func (h *Host) use(n int) { h.number, h.gen, h.proc = n, h.dir.gen(n), agentProcess{} }

// launched returns the newest generation with a launch, or 0. `thread exec` removes launch.json
// a moment before it writes agent.json, so Start leaves a mark that stays.
func (d threadDir) launched() int {
	for _, n := range slices.Backward(d.generations()) {
		for _, f := range []string{"started", "launch.json", "agent.json", "exit.json"} {
			if _, err := os.Stat(filepath.Join(d.gen(n), f)); err == nil {
				return n
			}
		}
	}
	return 0
}

// Own makes this process the session's only owner. The kernel takes the lock back when the
// process dies, however it dies.
func (h *Host) Own(ctx context.Context, wait time.Duration, kind, folder string) error {
	path := h.dir.path("worker.lock")
	for end := time.Now().Add(wait); ; {
		lock, err := lockFile(path, 0)
		if errors.Is(err, errLocked) && ctx.Err() == nil && time.Now().Before(end) {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if err != nil {
			var other workerFile
			if agent.ReadJSON(h.dir.worker(), &other) == nil && other.Process.Alive() {
				return InUse{other.Process.Pid}
			}
			return err
		}
		h.lock, h.kind, h.folder = lock, kind, folder
		if h.owned() {
			return h.inform()
		}
		h.Release()
		if _, err := os.Stat(string(h.dir)); err != nil {
			return err
		}
	}
}

// owned says that the lock we hold is still the session's. Its folder may have been removed.
func (h *Host) owned() bool {
	if h.lock == nil {
		return false
	}
	mine, err := h.lock.Stat()
	there, err2 := os.Stat(h.dir.path("worker.lock"))
	return err == nil && err2 == nil && os.SameFile(mine, there)
}

// inform writes who owns the session. The lock decides; the file is for people and `attach`.
func (h *Host) inform() error {
	return agent.WriteJSON(h.dir.worker(), workerFile{h.number, agent.FindProcess(os.Getpid()), h.kind, h.folder})
}

func (h *Host) Release() {
	if h.lock != nil {
		h.lock.Close()
		h.lock = nil
	}
}

// Remove deletes a session nobody has used. The agent must be gone.
func (h *Host) Remove() error { return os.RemoveAll(string(h.dir)) }

// Adopt finds the agent an earlier owner left. When it returns false, none of ours runs.
func (h *Host) Adopt() bool {
	n := h.dir.launched()
	if n == 0 {
		return false
	}
	h.use(n)
	h.started = time.Now()
	if !h.appears(5*time.Second) && h.takeBack() {
		return false
	}
	_ = agent.ReadJSON(filepath.Join(h.gen, "agent.json"), &h.proc)
	if h.proc.Agent.Alive() {
		return h.inform() == nil
	}
	h.clear()
	return false
}

// Launch says which agent to start, and with which conversation.
type Launch struct {
	Adapter   agent.ThreadAdapter
	Bin       string
	SessionID string
	Resume    bool
	HookLimit time.Duration
	// Keep is how long the agent may live on after its owner has died or left it.
	Keep time.Duration
	// Before is called with the launch's folder before anything is started.
	Before func(gen string) error
}

// Start starts an agent in a new generation. The session must be owned and have no agent.
func (h *Host) Start(l Launch) error {
	if !h.owned() { // an agent in a new folder would have no owner and no history
		return fmt.Errorf("the session's folder %s was removed", h.dir)
	}
	h.clear()
	h.dir.closeRequests()
	all := h.dir.generations()
	n := 1
	if len(all) > 0 {
		n = all[len(all)-1] + 1
	}
	h.use(n)
	if err := os.MkdirAll(h.gen, 0o700); err != nil {
		return err
	}
	if err := h.inform(); err != nil {
		return err
	}
	if l.Before != nil {
		if err := l.Before(h.gen); err != nil {
			return err
		}
	}
	hook, err := hookCommand()
	if err != nil {
		return err
	}
	// Room for the hook to say itself that nobody answered.
	argv, err := l.Adapter.Plan(l.Bin, agent.ThreadLaunch{Folder: h.folder, Dir: h.gen, Files: h.dir.files(), Hook: hook,
		HookLimit: l.HookLimit + time.Minute, SessionID: l.SessionID, Resume: l.Resume})
	if err != nil {
		return err
	}
	env := h.environ(l.Adapter, h.dir.name(), n, h.kind, "", l.HookLimit)
	if err := agent.WriteFile(filepath.Join(h.gen, "started"), nil); err != nil {
		return err
	}
	h.started = time.Now()
	if err := h.term.start(h.gen, launch{Argv: argv, Env: env, Dir: h.folder, Keep: &l.Keep}); err != nil {
		return err
	}
	for _, old := range all {
		if old < n-1 {
			_ = os.RemoveAll(h.dir.gen(old))
		}
	}
	return nil
}

func hookCommand() (string, error) {
	self, err := os.Executable()
	return quote(self) + " thread hook", err
}

// environ is what the agent runs with. The last variables tell the hooks where they belong.
func (h *Host) environ(a agent.ThreadAdapter, id string, generation int, kind, token string, limit time.Duration) []string {
	return append(a.Environ(agentEnviron(os.Environ(), token)),
		"VIBECAST_THREAD_ID="+id,
		fmt.Sprintf("VIBECAST_THREAD_GENERATION=%d", generation),
		"VIBECAST_THREAD_DIR="+string(h.dir),
		"VIBECAST_THREAD_AGENT="+kind,
		"VIBECAST_THREAD_HOOK_LIMIT="+limit.String(),
		"VIBECAST_HOME="+h.dir.home())
}

// Stop ends the agent and its terminal. It returns when both are gone.
func (h *Host) Stop(grace time.Duration) {
	if h.gen == "" {
		return
	}
	// An agent we have seen needs no files to be found: they may have been removed.
	if h.proc.Agent.Pid == 0 && !h.appears(0) && h.takeBack() {
		return
	}
	_ = agent.ReadJSON(filepath.Join(h.gen, "agent.json"), &h.proc)
	if h.proc.Agent.Alive() {
		_ = syscall.Kill(h.proc.Agent.Pid, syscall.SIGTERM)
		for end := time.Now().Add(grace); h.proc.Agent.Alive(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				log.Print("the agent did not end by itself")
				_ = syscall.Kill(h.proc.Agent.Pid, syscall.SIGKILL)
				end = time.Now().Add(time.Second)
			}
		}
	}
	h.clear()
	h.dir.closeRequests()
}

// clear removes the terminal of an agent that has ended. It waits for the agent's parent: that
// one ends the tmux server when it thinks nobody else will, and the next server has the same socket.
func (h *Host) clear() {
	exit := filepath.Join(h.gen, "exit.json")
	for end := time.Now().Add(2 * time.Second); h.proc.Parent.Alive() && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(exit); err == nil {
			break // it has said how the agent ended
		}
	}
	h.term.kill()
	for end := time.Now().Add(5 * time.Second); h.proc.Parent.Alive(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			_ = syscall.Kill(h.proc.Parent.Pid, syscall.SIGKILL)
			end = time.Now().Add(time.Second)
		}
	}
	_ = os.Remove(h.dir.path("tmux")) // the server leaves its socket, and that is what a sweep looks for
}

// closeRequests lets go of hooks that still wait for an answer nobody will give.
func (d threadDir) closeRequests() {
	files, _ := filepath.Glob(filepath.Join(d.requests(), "req_*.json"))
	for _, f := range files {
		id := strings.TrimSuffix(filepath.Base(f), ".json")
		if !strings.Contains(id, ".") {
			_, _ = agent.CloseRequest(d.requests(), id, agent.ClosedExpired)
		}
	}
}

// Exited says whether the agent has ended, and with which exit code. -1 means that a signal
// ended it, or that nobody knows. giveUp stops waiting for an agent that has not appeared.
func (h *Host) Exited(giveUp bool) (code int, ended bool) {
	e, ended := h.exited(giveUp)
	if e.Signal != "" {
		return -1, ended
	}
	return e.Code, ended
}

func (h *Host) exited(giveUp bool) (agentExit, bool) {
	if h.proc.Agent.Pid == 0 {
		_ = agent.ReadJSON(filepath.Join(h.gen, "agent.json"), &h.proc)
	}
	var e agentExit
	if agent.ReadJSON(filepath.Join(h.gen, "exit.json"), &e) == nil {
		return e, true
	}
	if h.proc.Agent.Pid == 0 {
		// On a busy machine it can take long to appear. Nobody waits for it when the wake is over, or
		// when the folder it would appear in was removed.
		if (time.Since(h.started) > h.t.ready || giveUp || h.lock != nil && !h.owned()) && h.takeBack() {
			return agentExit{Code: 127}, true // tmux or the small parent never got going
		}
		return e, false
	}
	if h.proc.Agent.Alive() || h.proc.Parent.Alive() {
		return e, false
	}
	// Both are gone. The parent may have been a moment from writing the file.
	time.Sleep(200 * time.Millisecond)
	if agent.ReadJSON(filepath.Join(h.gen, "exit.json"), &e) == nil {
		return e, true
	}
	return agentExit{Code: -1, Signal: "unknown"}, true
}

// appears waits for a sign that the agent was started.
func (h *Host) appears(within time.Duration) bool {
	for end := time.Now().Add(within); ; time.Sleep(50 * time.Millisecond) {
		if agent.ReadJSON(filepath.Join(h.gen, "agent.json"), &h.proc) == nil {
			return true
		}
		if _, err := os.Stat(filepath.Join(h.gen, "exit.json")); err == nil {
			return true
		}
		if _, err := os.Stat(h.gen); os.IsNotExist(err) || time.Now().After(end) {
			return false // it was removed, and nothing can appear in it, or it takes too long
		}
	}
}

// takeBack undoes a launch that has shown nothing yet. When it returns true, no agent runs and
// none can start any more. The one who removes launch.json decides: `thread exec` starts nothing
// without it.
func (h *Host) takeBack() bool {
	if h.appears(0) {
		return false
	}
	if os.Remove(filepath.Join(h.gen, "launch.json")) != nil && h.appears(5*time.Second) {
		return false // it was just starting
	}
	h.term.kill()
	return !h.appears(500 * time.Millisecond)
}

// ── What a session needs from it ─────────────────────────────────────────────

func (h *Host) Runtime() agent.Runtime {
	return agent.Runtime{Pane: h.term, Spool: filepath.Join(h.gen, "hooks.jsonl"), Requests: h.dir.requests(), Whole: true}
}

func (h *Host) Running() bool    { return h.proc.Agent.Alive() }
func (h *Host) Held() bool       { return h.term.Held() }
func (h *Host) Requests() string { return h.dir.requests() }

func (h *Host) Screen() string {
	s, _ := h.term.Capture()
	return strings.TrimSpace(ansi.ReplaceAllString(s, ""))
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;:?]*[A-Za-z]")

// ReadyWithin and SubmitWithin are the times an agent has to start, and to take a message.
func (h *Host) ReadyWithin() time.Duration  { return h.t.ready }
func (h *Host) SubmitWithin() time.Duration { return h.t.submit }

// ErrNoAgent means that the session has no terminal to open.
var ErrNoAgent = errors.New("no agent runs in this session")

// Attach opens the running terminal for a person.
func (h *Host) Attach() error {
	if h.gen == "" || !h.appears(5*time.Second) || !h.Running() {
		return ErrNoAgent
	}
	return h.term.attach()
}

// takenPane types even while a person has the terminal. Only for stopping the agent.
type takenPane struct{ tmux }

func (p takenPane) Lock() (func(), error) {
	f, err := lockFile(p.dir.path("pane.lock"), 5*time.Second)
	if err != nil {
		return nil, err
	}
	return func() { f.Close() }, nil
}

// Interrupt stops the agent's turn, also under the hands of a person: they asked to stop.
func (h *Host) Interrupt(a agent.ThreadAdapter) error {
	return a.Attach(agent.Runtime{Pane: takenPane{h.term}}).Interrupt()
}

// Compose returns what is typed for a message. A long one is put in a file.
func (h *Host) Compose(key, text string) (string, error) { return h.dir.compose(key, text) }

func (d threadDir) compose(key, text string) (string, error) {
	composed := agent.Compose(key, text)
	if len(composed) <= longText {
		return composed, nil
	}
	file := filepath.Join(d.files(), key+".txt")
	if err := agent.WriteFile(file, []byte(text)); err != nil {
		return "", err
	}
	return agent.Compose(key, "This message is too long for the terminal. Read all of it before you answer, it is in the file "+file), nil
}

// Sweep ends what a dead owner has left and nothing looks after. An agent whose `thread exec`
// lives is left alone: that one knows how long to wait. It reports whether the session is now
// owned by the caller, with no agent running.
func (h *Host) Sweep() bool {
	if h.proc.Parent.Alive() {
		return false
	}
	lock, err := lockFile(h.dir.path("worker.lock"), 0)
	if err != nil {
		return false
	}
	h.lock = lock
	if n := h.dir.launched(); n > 0 {
		h.use(n)
		_ = agent.ReadJSON(filepath.Join(h.gen, "agent.json"), &h.proc)
	}
	if h.proc.Parent.Alive() {
		h.Release()
		return false
	}
	if h.proc.Agent.Alive() {
		h.Stop(3 * time.Second)
	} else if _, err := os.Stat(h.dir.path("tmux")); err == nil {
		h.clear()
	}
	return true
}
