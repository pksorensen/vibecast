package thread

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pksorensen/vibecast/internal/agent"
)

// Every thread has its own tmux server, on a socket in its own folder. There is one window with
// one pane, and the agent is the only thing that runs in it.

const (
	paneID   = "%0"
	tmuxConf = `set -g remain-on-exit on
set -g escape-time 0
set -g history-limit 20000
set -g default-terminal "tmux-256color"
set -g status-left ""
set -g status-right "messages from the web wait while you are here. ctrl-b d leaves "
set -g status-right-length 80
`
)

type tmux struct{ dir threadDir }

func (t tmux) cmd(args ...string) *exec.Cmd {
	// The socket is named from inside the folder, because a socket's path has room for only 107 bytes.
	c := exec.Command("tmux", append([]string{"-S", "tmux", "-f", "tmux.conf"}, args...)...)
	c.Dir = string(t.dir)
	c.Env = tmuxEnviron()
	return c
}

func (t tmux) run(args ...string) (string, error) {
	out, err := t.cmd(args...).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		err = fmt.Errorf("tmux %s: %s", args[0], strings.TrimSpace(string(exit.Stderr)))
	}
	return string(out), err
}

// tmuxEnviron keeps the server's own environment small: anything in it can be read by whoever
// opens a window there.
func tmuxEnviron() []string {
	env := []string{"TERM=xterm-256color"}
	for _, k := range []string{"HOME", "PATH", "LANG", "LC_ALL", "USER", "SHELL"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func (t tmux) kill() { _, _ = t.run("kill-server") }

func (t tmux) Capture() (string, error) { return t.run("capture-pane", "-p", "-e", "-t", paneID) }

func (t tmux) Key(name string) error {
	_, err := t.run("send-keys", "-t", paneID, name)
	return err
}

func (t tmux) Paste(text string) error {
	load := t.cmd("load-buffer", "-b", "message", "-")
	load.Stdin = strings.NewReader(text)
	if out, err := load.CombinedOutput(); err != nil {
		return fmt.Errorf("tmux load-buffer: %s", strings.TrimSpace(string(out)))
	}
	_, err := t.run("paste-buffer", "-p", "-d", "-b", "message", "-t", paneID)
	return err
}

// ── Who has the terminal ─────────────────────────────────────────────────────

// Held says whether a person has the terminal. `thread attach` announces itself in a file before
// it opens it; somebody who attaches with plain tmux is seen as a client.
func (t tmux) Held() bool {
	var p agent.Process
	if agent.ReadJSON(t.dir.path("held.json"), &p) == nil && p.Alive() {
		return true
	}
	out, err := t.run("list-clients")
	return err == nil && strings.TrimSpace(out) != ""
}

func (t tmux) Lock() (func(), error) {
	f, err := lockFile(t.dir.path("pane.lock"), time.Second)
	if err != nil {
		return nil, err
	}
	if t.Held() {
		f.Close()
		return nil, errors.New("a person has the terminal")
	}
	return func() { f.Close() }, nil
}

// attach opens the terminal for a person and holds web messages until they leave.
func (t tmux) attach() error {
	held := t.dir.path("held.json")
	f, err := lockFile(t.dir.path("pane.lock"), 15*time.Second)
	if err != nil {
		return err
	}
	err = agent.WriteJSON(held, agent.FindProcess(os.Getpid()))
	f.Close()
	if err != nil {
		return err
	}
	defer os.Remove(held)
	c := t.cmd("attach-session", "-t", "thread")
	c.Env = append(c.Env, "TERM="+os.Getenv("TERM"))
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run()
}

// ── The agent process ────────────────────────────────────────────────────────

type launch struct {
	Argv []string `json:"argv"`
	Env  []string `json:"env"`
	Dir  string   `json:"dir"`
	// Keep makes `thread exec` look after an agent whose owner is gone, and end it after this
	// time. A thread has none: its runner comes back.
	Keep *time.Duration `json:"keep,omitempty"`
}

// agentProcess is written by the small parent around the agent, which can tell how it ended.
type agentProcess struct {
	Parent agent.Process `json:"parent"`
	Agent  agent.Process `json:"agent"`
}

type agentExit struct {
	Code   int    `json:"code"`
	Signal string `json:"signal,omitempty"`
}

// start runs argv in the pane. The command line goes through a file: tmux takes about 16 KB,
// and a message can be longer.
func (t tmux) start(gen string, l launch) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if err := agent.WriteFile(t.dir.path("tmux.conf"), []byte(tmuxConf)); err != nil {
		return err
	}
	file := filepath.Join(gen, "launch.json")
	if err := agent.WriteJSON(file, l); err != nil {
		return err
	}
	// tmux expands formats in the folder's name, and "#(...)" runs a command.
	folder := strings.ReplaceAll(l.Dir, "#", "##")
	_, err = t.run("new-session", "-d", "-s", "thread", "-x", "180", "-y", "50", "-c", folder, self, "thread", "exec", file)
	return err
}

// Exec is `thread exec`: it starts the agent in the pane and writes down how it ended.
func Exec(file string) int {
	gen := filepath.Dir(file)
	b, err := os.ReadFile(file)
	var l launch
	if err == nil {
		err = json.Unmarshal(b, &l)
	}
	if err == nil {
		err = os.Remove(file) // an agent is started once per file
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT)
	told := make(chan struct{}) // closed when we are asked to end
	var mind *minder
	if l.Keep != nil {
		mind = &minder{dir: threadDir(filepath.Dir(gen)), gen: gen, keep: *l.Keep, told: told}
	}
	c := &exec.Cmd{Path: l.Argv[0], Args: l.Argv, Env: l.Env, Dir: l.Dir, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
	end := agentExit{Code: 127}
	if err := c.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		go func() { <-signals; close(told) }()
	} else {
		err := agent.WriteJSON(filepath.Join(gen, "agent.json"), agentProcess{agent.FindProcess(os.Getpid()), agent.FindProcess(c.Process.Pid)})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		go func() {
			var once sync.Once
			for s := range signals {
				if s == syscall.SIGTERM || s == syscall.SIGHUP {
					once.Do(func() { close(told) })
					_ = c.Process.Signal(s)
				}
			}
		}()
		if mind != nil {
			mind.start(c.Process)
		}
		_ = c.Wait()
		end.Code = c.ProcessState.ExitCode()
		if ws, ok := c.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			end.Signal = ws.Signal().String()
		}
	}
	if err := agent.WriteJSON(filepath.Join(gen, "exit.json"), end); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	if mind != nil {
		mind.finish()
	}
	return max(end.Code, 0)
}

// minder is the part of `thread exec` that prevents orphans. The session's owner holds
// worker.lock while it lives. When the lock has been free for long enough, nobody is coming back.
// When the session's folder is removed, nobody can: the socket was in it, and what the hooks write.
type minder struct {
	dir   threadDir
	gen   string
	keep  time.Duration
	told  chan struct{}
	ended chan struct{}
	lock  chan *os.File // the lock, when the minder ended the agent
}

func (m *minder) start(p *os.Process) {
	m.ended, m.lock = make(chan struct{}), make(chan *os.File, 1)
	go func() { m.lock <- m.watch(p) }()
}

func (m *minder) removed() bool {
	_, err := os.Stat(m.gen)
	return os.IsNotExist(err)
}

func (m *minder) watch(p *os.Process) *os.File {
	var free time.Time
	for {
		select {
		case <-m.ended:
			return nil
		case <-time.After(time.Second):
		}
		var lock *os.File
		if !m.removed() {
			var err error
			if lock, err = lockFile(m.dir.path("worker.lock"), 0); err != nil {
				free = time.Time{}
				continue
			}
			if free.IsZero() {
				free = time.Now()
			}
			if time.Since(free) < m.keep || (tmux{m.dir}).Held() {
				lock.Close()
				continue
			}
			m.dir.closeRequests()
		}
		_ = p.Signal(syscall.SIGTERM)
		select {
		case <-m.ended:
		case <-time.After(10 * time.Second):
			_ = p.Kill()
		}
		return lock
	}
}

// finish ends the terminal after the agent, unless the owner does. A later agent of the same
// session has the same socket, so it first makes sure that the server is its own.
func (m *minder) finish() {
	var lock *os.File
	if m.ended != nil {
		close(m.ended)
		lock = <-m.lock
	}
	env := strings.Split(os.Getenv("TMUX"), ",") // socket, server pid, session
	for lock == nil {
		if m.removed() {
			// Nobody can reach the server by its socket. It is ours if it is our parent.
			if len(env) > 1 && env[1] == strconv.Itoa(os.Getppid()) {
				_ = syscall.Kill(os.Getppid(), syscall.SIGTERM)
			}
			return
		}
		select {
		case <-m.told:
			return
		case <-time.After(time.Second):
		}
		lock, _ = lockFile(m.dir.path("worker.lock"), 0)
	}
	defer lock.Close()
	all := m.dir.generations()
	server, err := tmux{m.dir}.run("display-message", "-p", "#{pid}")
	if err == nil && len(env) > 1 && env[1] == strings.TrimSpace(server) && len(all) > 0 && m.dir.gen(all[len(all)-1]) == m.gen {
		// The server ends us with it, so its socket goes first and a signal has to do.
		_ = os.Remove(m.dir.path("tmux"))
		pid, _ := strconv.Atoi(env[1])
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
}
