// Package thread runs one long-lived conversation with a coding agent: `vibecast thread run`.
//
// A worker lives for one wake. It starts or resumes the agent in a tmux of its own, passes
// messages and answers in, reports what happens, and ends when the thread sleeps. It can be
// killed at any time: the agent stays, and the next worker with the same specification goes on
// from what is on disk.
//
// Nothing here knows which agent it runs. That is in internal/agent.
package thread

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/pksorensen/vibecast/internal/agent"
	"github.com/pksorensen/vibecast/internal/util"
)

// Exit codes of `thread run`.
const (
	ExitSlept      = 0
	ExitOther      = 1
	ExitCrashed    = 10
	ExitLogin      = 11
	ExitNoSession  = 12
	ExitInUse      = 13
	ExitSuperseded = 14
)

// Spec is what the runner writes for one wake. It holds the thread's token.
type Spec struct {
	Server           string `json:"server"`
	Token            string `json:"token"`
	ThreadID         string `json:"threadId"`
	Generation       int    `json:"generation"`
	Folder           string `json:"folder"`
	AgentKind        string `json:"agentKind"`
	AgentSessionID   string `json:"agentSessionId"`
	Model            string `json:"model"`
	Effort           string `json:"effort"`
	PermissionPolicy string `json:"permissionPolicy"`
	StateDir         string `json:"stateDir"`
	PolicyFile       string `json:"policyFile"` // the runner's; only "remote" is read
}

var (
	threadIDRe = regexp.MustCompile(`^thr_[a-z2-7]{20}$`)
	// These come from the platform and end up in a file name and on the agent's command line.
	sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{7,127}$`)
	argumentRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/[\]-]{0,99}$`)
)

func LoadSpec(path string) (*Spec, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s holds a token and must have mode 0600", path)
	}
	var s Spec
	if err := agent.ReadJSON(path, &s); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	switch {
	case !threadIDRe.MatchString(s.ThreadID):
		return nil, errors.New("threadId is missing or invalid")
	case s.Generation <= 0:
		return nil, errors.New("generation is missing")
	case s.Server == "" || s.Token == "":
		return nil, errors.New("server or token is missing")
	case !filepath.IsAbs(s.Folder) || !filepath.IsAbs(s.StateDir):
		return nil, errors.New("folder and stateDir must be absolute paths")
	case s.AgentSessionID != "" && !sessionIDRe.MatchString(s.AgentSessionID):
		return nil, errors.New("agentSessionId is invalid")
	case s.Model != "" && !argumentRe.MatchString(s.Model):
		return nil, errors.New("model is invalid")
	case s.Effort != "" && !argumentRe.MatchString(s.Effort):
		return nil, errors.New("effort is invalid")
	case s.PermissionPolicy != "ask" && s.PermissionPolicy != "auto":
		return nil, errors.New(`permissionPolicy must be "ask" or "auto"`)
	}
	if !strings.Contains(s.Server, "://") {
		scheme := "https://"
		if util.IsLocalHost(s.Server) {
			scheme = "http://"
		}
		s.Server = scheme + s.Server
	}
	s.Server = strings.TrimRight(s.Server, "/")
	if st, err := os.Stat(s.Folder); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("the folder %s does not exist", s.Folder)
	}
	return &s, nil
}

// ── Folders ──────────────────────────────────────────────────────────────────

// threadDir is <state>/<thread id>. What belongs to one wake is in gen-<n> below it.
type threadDir string

func (d threadDir) path(name string) string { return filepath.Join(string(d), name) }
func (d threadDir) gen(n int) string        { return d.path(fmt.Sprintf("gen-%d", n)) }
func (d threadDir) requests() string        { return d.path("requests") }
func (d threadDir) files() string           { return d.path("files") }
func (d threadDir) home() string            { return d.path("home") }
func (d threadDir) name() string            { return filepath.Base(string(d)) }
func (d threadDir) worker() string          { return d.path("worker.json") }

// generations lists the wakes that have left files, oldest first.
func (d threadDir) generations() []int {
	entries, _ := os.ReadDir(string(d))
	var out []int
	for _, e := range entries {
		var n int
		if _, err := fmt.Sscanf(e.Name(), "gen-%d", &n); err == nil && e.Name() == fmt.Sprintf("gen-%d", n) {
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out
}

// openThreadDir makes the folders of a thread. Without a generation it leaves out what only a
// thread's worker needs.
func openThreadDir(state, id string, generation int) (threadDir, error) {
	d := threadDir(filepath.Join(state, id))
	folders := []string{string(d), d.requests(), d.files(), d.home()}
	if generation > 0 {
		folders = append(folders, d.gen(generation), filepath.Join(state, "locks"))
	}
	for _, p := range folders {
		if err := os.MkdirAll(p, 0o700); err != nil {
			return "", err
		}
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(string(d), &fs); err != nil {
		return "", err
	}
	if uint32(fs.Type) == 0x01021994 || uint32(fs.Type) == 0x858458f6 { // tmpfs, ramfs
		return "", fmt.Errorf("%s is in memory and would be lost at a restart", state)
	}
	return d, nil
}

// lockFile takes a lock that the kernel drops when the process dies.
var errLocked = errors.New("locked by another process")

func lockFile(path string, wait time.Duration) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for end := time.Now().Add(wait); ; time.Sleep(50 * time.Millisecond) {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if time.Now().After(end) {
			f.Close()
			return nil, fmt.Errorf("%s is %w", path, errLocked)
		}
	}
}

// ── Times ────────────────────────────────────────────────────────────────────

// timing is fixed by the contract. The environment can shorten it for tests.
type timing struct {
	idle        time.Duration // from the last turn to sleep
	requestWait time.Duration // an open request keeps the agent awake this long
	lease       time.Duration
	ready       time.Duration // for the agent to start
	submit      time.Duration // from typing to the agent's receipt
	flush       time.Duration // for the last events, when the server is away
	refused     time.Duration // the server refuses the token this long: the thread moved on
}

func timings() timing {
	get := func(name string, d time.Duration) time.Duration {
		if v, err := time.ParseDuration(os.Getenv("VIBECAST_THREAD_" + name)); err == nil && v > 0 {
			return v
		}
		return d
	}
	return timing{
		idle:        get("IDLE", 10*time.Minute),
		requestWait: get("REQUEST_WAIT", 8*time.Minute),
		lease:       get("LEASE", 20*time.Second),
		ready:       get("READY", 80*time.Second),
		submit:      get("SUBMIT", 90*time.Second),
		flush:       get("FLUSH", time.Hour),
		refused:     get("REFUSED", time.Minute),
	}
}

// hookLimit is how long a hook waits by a request. It is longer than requestWait, so that the
// worker puts the thread to sleep before the hook gives up.
func (t timing) hookLimit() time.Duration { return t.requestWait + 30*time.Second }
