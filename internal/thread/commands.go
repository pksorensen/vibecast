package thread

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pksorensen/vibecast/internal/agent"
	"github.com/pksorensen/vibecast/internal/session"
)

// Hook is `thread hook`: what the agent's hooks run. The thread comes from the environment, so
// two threads in one folder never mix.
func Hook(in io.Reader, out io.Writer) error {
	id, dir := os.Getenv("VIBECAST_THREAD_ID"), os.Getenv("VIBECAST_THREAD_DIR")
	generation, err := strconv.Atoi(os.Getenv("VIBECAST_THREAD_GENERATION"))
	if !threadIDRe.MatchString(id) || filepath.Base(dir) != id || err != nil {
		return errors.New("this hook only works inside a thread")
	}
	a, err := agent.ThreadFor(agent.Kind(os.Getenv("VIBECAST_THREAD_AGENT")))
	if err != nil {
		return err
	}
	limit, err := time.ParseDuration(os.Getenv("VIBECAST_THREAD_HOOK_LIMIT"))
	if err != nil {
		limit = timings().hookLimit()
	}
	d := threadDir(dir)
	return agent.RunHook(a, filepath.Join(d.gen(generation), "hooks.jsonl"), d.requests(), generation, limit, in, out)
}

// Listed is one line of `thread list`: a worker, or an agent that has lost its worker.
type Listed struct {
	ThreadID   string `json:"threadId"`
	Generation int    `json:"generation"`
	Pid        int    `json:"pid"`
	StartTime  int64  `json:"startTime"`
	BootID     string `json:"bootId"`
	Alive      bool   `json:"alive"`
	AgentKind  string `json:"agentKind"`
	AgentAlive bool   `json:"agentAlive"`
}

func List(state string) ([]Listed, error) {
	entries, err := os.ReadDir(state)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	out := []Listed{}
	for _, e := range entries {
		if !threadIDRe.MatchString(e.Name()) {
			continue
		}
		dir := threadDir(filepath.Join(state, e.Name()))
		var f workerFile
		if agent.ReadJSON(dir.worker(), &f) != nil {
			continue
		}
		l := Listed{
			ThreadID: e.Name(), Generation: f.Generation, Pid: f.Process.Pid, StartTime: f.Process.StartTime, BootID: f.Process.BootID,
			Alive: f.Process.Alive(), AgentKind: f.AgentKind, AgentAlive: dir.agentProcess(f.Generation).Alive(),
		}
		if l.Alive || l.AgentAlive {
			out = append(out, l)
		}
	}
	return out, nil
}

func (d threadDir) agentProcess(generation int) agent.Process {
	var p agentProcess
	_ = agent.ReadJSON(filepath.Join(d.gen(generation), "agent.json"), &p)
	return p.Agent
}

func findThread(state, id string) (threadDir, error) {
	if !threadIDRe.MatchString(id) {
		return "", fmt.Errorf("%q is not a thread id", id)
	}
	if state == "" {
		b, err := os.ReadFile(filepath.Join(session.VibecastDir(), "threads", id))
		if err != nil {
			return "", fmt.Errorf("thread %s is not known here; say where its state is with --state", id)
		}
		state = strings.TrimSpace(string(b))
	}
	dir := threadDir(filepath.Join(state, id))
	if _, err := os.Stat(string(dir)); err != nil {
		return "", err
	}
	return dir, nil
}

// Attach opens the running terminal for a person.
func Attach(state, id string) error {
	dir, err := findThread(state, id)
	if err != nil {
		return err
	}
	var f workerFile
	if agent.ReadJSON(dir.worker(), &f) != nil || !dir.agentProcess(f.Generation).Alive() {
		return fmt.Errorf("thread %s is asleep. Send it a message to wake it, or use `vibecast thread release %s`", id, id)
	}
	return tmux{dir}.attach()
}

// Release ends the agent and says how to carry on without vibecast.
func Release(state, id string, out io.Writer) error {
	dir, err := findThread(state, id)
	if err != nil {
		return err
	}
	var f workerFile
	if err := agent.ReadJSON(dir.worker(), &f); err != nil {
		return fmt.Errorf("thread %s has never run here", id)
	}
	if f.Process.Alive() || dir.agentProcess(f.Generation).Alive() {
		if !f.Process.Alive() {
			return errors.New("the agent runs but its worker does not; wait until the runner has started a new one")
		}
		mark := dir.path("release.json")
		if err := agent.WriteJSON(mark, map[string]any{"at": time.Now().UTC()}); err != nil {
			return err
		}
		for end := time.Now().Add(closeGrace + 10*time.Second); ; time.Sleep(100 * time.Millisecond) {
			if _, err := os.Stat(mark); os.IsNotExist(err) {
				break
			}
			if time.Now().After(end) {
				_ = os.Remove(mark)
				return errors.New("the worker did not let go of the session")
			}
		}
	}
	var t talks
	if err := agent.ReadJSON(dir.path("sessions.json"), &t); err != nil || !t.Begun {
		return errors.New("the thread has no conversation yet")
	}
	a, err := agent.ThreadFor(agent.Kind(f.AgentKind))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "The session is free. Carry on with:\n\n  cd %s && %s\n\nEnd it there before you send the thread a new message.\n",
		quote(f.Folder), a.ResumeCommand(t.IDs[len(t.IDs)-1]))
	return nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

type Probed struct {
	Kind    agent.Kind `json:"kind"`
	Version string     `json:"version,omitempty"`
	Ready   bool       `json:"ready"`
	Reason  string     `json:"reason,omitempty"`
	// Models is left out when unknown; an empty list means that none can be used.
	Models []agent.Model `json:"models,omitzero"`
}

type Choice struct {
	Kind   agent.Kind    `json:"kind"`
	Models []agent.Model `json:"models"`
}

// Choices reports the models of every agent that has a known list. It starts nothing and needs
// neither the agents nor a network, so a runner can ask while no thread is awake.
func Choices() []Choice {
	out := []Choice{}
	for _, a := range agent.ThreadAdapters() {
		if m := a.Models(); m != nil {
			out = append(out, Choice{Kind: a.Kind(), Models: m})
		}
	}
	return out
}

// Probe reports the installed agents that can run threads.
func Probe(ctx context.Context) []Probed {
	out := []Probed{}
	for _, a := range agent.ThreadAdapters() {
		if agent.NamesItself(a) {
			continue // see run
		}
		bin, err := exec.LookPath(a.BinaryName())
		if err != nil {
			continue
		}
		one, cancel := context.WithTimeout(ctx, 12*time.Second)
		r, err := a.Preflight(one, bin)
		if err != nil && one.Err() != nil {
			err = fmt.Errorf("%s did not answer in time", a.BinaryName())
		}
		cancel()
		p := Probed{Kind: a.Kind(), Version: r.Version, Ready: r.Ready && err == nil, Reason: r.Reason, Models: a.Models()}
		if err != nil {
			p.Reason = err.Error()
		}
		if _, err := exec.LookPath("tmux"); err != nil {
			p.Ready, p.Reason = false, "tmux is not installed"
		}
		out = append(out, p)
	}
	return out
}

func PrintJSON(out io.Writer, v any) error {
	e := json.NewEncoder(out)
	e.SetIndent("", "  ")
	return e.Encode(v)
}
