package thread

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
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
	_, err = t.run("new-session", "-d", "-s", "thread", "-x", "180", "-y", "50", "-c", l.Dir, self, "thread", "exec", file)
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
	c := &exec.Cmd{Path: l.Argv[0], Args: l.Argv, Env: l.Env, Dir: l.Dir, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
	end := agentExit{Code: 127}
	if err := c.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
	} else {
		err := agent.WriteJSON(filepath.Join(gen, "agent.json"), agentProcess{agent.FindProcess(os.Getpid()), agent.FindProcess(c.Process.Pid)})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		go func() {
			for s := range signals {
				if s == syscall.SIGTERM || s == syscall.SIGHUP {
					_ = c.Process.Signal(s)
				}
			}
		}()
		_ = c.Wait()
		end.Code = c.ProcessState.ExitCode()
		if ws, ok := c.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			end.Signal = ws.Signal().String()
		}
	}
	if err := agent.WriteJSON(filepath.Join(gen, "exit.json"), end); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	return max(end.Code, 0)
}
