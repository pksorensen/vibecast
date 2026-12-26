// fake-agent is a small terminal program that stands in for a coding agent in thread tests. It
// needs no model and no account, and it has a real agent's traps:
//
//   - text starting with "!" is run as a command, and "/" is taken as one of its own
//   - text typed during a turn waits in a queue, and a queue entry on disk is not the conversation
//   - Enter in a permission dialog approves
//   - an unknown session cannot be resumed
//
// The first word of a message says what it does; see act.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type agent struct {
	mu         sync.Mutex
	id, talk   string
	hook       string
	auto       bool
	log        []string
	draft      string
	busy       string
	absorb     bool // a tool is running, so queued text joins this turn
	queue      []string
	dialog     string
	decide     chan bool
	stop       chan struct{}
	background int
}

type said struct {
	At   time.Time `json:"at"`
	Who  string    `json:"who"`
	Text string    `json:"text"`
	Turn string    `json:"turn,omitempty"`
}

func home() string {
	if d := os.Getenv("FAKE_AGENT_HOME"); d != "" {
		return d
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".vibecast-fake-agent")
}

func id(prefix string) string {
	b := make([]byte, 6)
	rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func main() {
	a := &agent{decide: make(chan bool)}
	prompt, resume, start := "", false, "new"
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "version":
			fmt.Println("0.1.0")
			return
		case "login":
			if _, err := os.Stat(filepath.Join(home(), "signed-out")); err == nil {
				os.Exit(1)
			}
			return
		case "--auto":
			a.auto = true
		case "--hook":
			i++
			a.hook = args[i]
		case "--new", "--resume":
			resume = args[i] == "--resume"
			i++
			a.id = args[i]
		case "--":
			prompt = strings.Join(args[i+1:], " ")
			i = len(args)
		}
	}
	if a.id == "" {
		a.id = id("fake-")
	}
	os.MkdirAll(home(), 0o700)
	a.talk = filepath.Join(home(), a.id+".talk")
	if resume {
		start = "resumed"
		if _, err := os.Stat(a.talk); err != nil {
			fmt.Println("no such conversation:", a.id)
			os.Exit(1)
		}
	}
	stty := func(s ...string) {
		c := exec.Command("stty", s...)
		c.Stdin = os.Stdin
		c.Run()
	}
	stty("raw", "-echo")
	fmt.Print("\x1b[?2004h")
	go func() {
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGTERM, syscall.SIGHUP)
		<-c
		stty("sane")
		os.Exit(0)
	}()
	if _, err := os.Stat("untrusted"); err == nil {
		fmt.Print("TRUST THIS PLACE? (y/N)\r\n")
		select {}
	}
	a.call(map[string]any{"what": "hello", "text": start})
	if prompt != "" {
		a.enter(prompt)
	}
	a.draw()
	a.keys()
}

func (a *agent) call(payload map[string]any) []byte {
	payload["session"], payload["talk"] = a.id, a.talk
	in, _ := json.Marshal(payload)
	c := exec.Command("sh", "-c", a.hook)
	c.Stdin = bytes.NewReader(in)
	out, _ := c.Output()
	return out
}

func (a *agent) write(s said) {
	f, err := os.OpenFile(a.talk, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	s.At = time.Now().UTC()
	b, _ := json.Marshal(s)
	f.Write(append(b, '\n'))
}

func (a *agent) draw() {
	a.mu.Lock()
	defer a.mu.Unlock()
	var b strings.Builder
	b.WriteString("\x1b[H\x1b[2J")
	from := max(0, len(a.log)-12)
	for _, l := range a.log[from:] {
		if len(l) > 150 {
			l = l[:150]
		}
		b.WriteString(strings.ReplaceAll(l, "\n", " | ") + "\n")
	}
	if a.busy != "" {
		b.WriteString("(" + a.busy + ")\n")
	}
	if a.dialog != "" {
		b.WriteString("ALLOW? " + a.dialog + "  [ENTER = yes, n = no]\n")
	} else {
		draft := a.draft
		if len(draft) > 200 {
			draft = fmt.Sprintf("<%d characters>", len(draft))
		}
		b.WriteString("=== type ===\n" + draft + "\n=== end ===\n")
	}
	fmt.Print(strings.ReplaceAll(b.String(), "\n", "\r\n"))
}

func (a *agent) keys() {
	buf := make([]byte, 64*1024)
	var in []byte
	const open, shut = "\x1b[200~", "\x1b[201~"
	for {
		n, err := os.Stdin.Read(buf)
		if err != nil {
			os.Exit(0)
		}
		in = append(in, buf[:n]...)
		for len(in) > 0 {
			if bytes.HasPrefix(in, []byte(open)) {
				end := bytes.Index(in, []byte(shut))
				if end < 0 {
					break
				}
				a.mu.Lock()
				if a.dialog == "" {
					a.draft += strings.ReplaceAll(string(in[len(open):end]), "\r", "\n")
				}
				a.mu.Unlock()
				in = in[end+len(shut):]
				continue
			}
			if in[0] == 0x1b && len(in) > 1 && len(in) < len(open) && bytes.HasPrefix([]byte(open), in) {
				break
			}
			k := in[0]
			in = in[1:]
			a.key(k)
		}
		a.draw()
	}
}

func (a *agent) key(k byte) {
	a.mu.Lock()
	dialog, draft := a.dialog, a.draft
	switch {
	case dialog != "":
		a.mu.Unlock()
		if k == '\r' || k == 'n' || k == 0x1b {
			select {
			case a.decide <- k == '\r':
			case <-time.After(time.Second):
			}
		}
		return
	case k == '\r':
		a.draft = ""
	case k == 0x15:
		a.draft = ""
	case k == 0x1b:
		if a.stop != nil {
			close(a.stop)
			a.stop = nil
		}
	case k >= 0x20 && k < 0x7f:
		a.draft += string(k)
	}
	a.mu.Unlock()
	if k == '\r' && strings.TrimSpace(draft) != "" {
		a.enter(draft)
	}
}

// enter is what pressing Enter does.
func (a *agent) enter(text string) {
	switch {
	case strings.HasPrefix(text, "!"):
		out, _ := exec.Command("sh", "-c", text[1:]).CombinedOutput()
		a.say("RAN A COMMAND: "+string(out), "")
		return
	case strings.HasPrefix(text, "/exit"):
		os.Exit(0)
	case strings.HasPrefix(text, "/new"):
		a.id = id("fake-")
		a.talk = filepath.Join(home(), a.id+".talk")
		a.call(map[string]any{"what": "hello", "text": "cleared"})
		return
	case strings.HasPrefix(text, "/"):
		a.say("UNKNOWN COMMAND "+text, "")
		return
	}
	a.mu.Lock()
	if a.busy != "" {
		a.queue = append(a.queue, text)
		a.mu.Unlock()
		a.write(said{Who: "queue", Text: text})
		go a.call(map[string]any{"what": "submit", "text": text})
		return
	}
	a.busy, a.stop = "working", make(chan struct{})
	a.mu.Unlock()
	turn := id("t")
	a.call(map[string]any{"what": "submit", "text": text, "turn": turn})
	a.write(said{Who: "person", Text: text, Turn: turn})
	go a.turn(text, turn)
}

func (a *agent) say(text, turn string) {
	if turn != "" {
		a.write(said{Who: "agent", Text: text, Turn: turn})
	}
	a.mu.Lock()
	a.log = append(a.log, "* "+text)
	a.mu.Unlock()
}

func (a *agent) turn(text, turn string) {
	for {
		a.mu.Lock()
		stop := a.stop
		a.log = append(a.log, "> "+text)
		a.mu.Unlock()
		a.draw()
		reply, what := a.act(text, turn, stop)
		for _, late := range a.takeQueue(false) {
			a.write(said{Who: "person", Text: late, Turn: turn})
			reply += " / also: " + body(late)
		}
		if what == "idle" {
			a.say(reply, turn)
		}
		a.mu.Lock()
		background := a.background
		a.mu.Unlock()
		a.call(map[string]any{"what": what, "text": reply, "turn": turn, "background": background})
		next := a.takeQueue(true)
		a.draw()
		if len(next) == 0 {
			return
		}
		text, turn = strings.Join(next, "\n"), id("t")
		a.write(said{Who: "person", Text: text, Turn: turn})
	}
}

// takeQueue returns what was typed during the turn. During text it waits for the next turn;
// after a tool it joins the running one.
func (a *agent) takeQueue(ended bool) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !ended && !a.absorb {
		return nil
	}
	q := a.queue
	a.queue, a.absorb = nil, false
	if ended && len(q) == 0 {
		a.busy, a.stop = "", nil
	} else if ended {
		a.stop = make(chan struct{})
	}
	return q
}

var wrapper = regexp.MustCompile(`(?m)^\[thr:[^\]]*\]\n`)

func body(text string) string { return strings.TrimSpace(wrapper.ReplaceAllString(text, "")) }

func (a *agent) act(text, turn string, stop chan struct{}) (reply, what string) {
	b := body(text)
	word, rest, _ := strings.Cut(b, " ")
	seconds, _ := strconv.ParseFloat(rest, 64)
	wait := func() bool {
		select {
		case <-stop:
			return false
		case <-time.After(time.Duration(seconds * float64(time.Second))):
			return true
		}
	}
	switch word {
	case "busy": // writes for a while; queued text becomes a turn of its own
		if !wait() {
			return "", "stopped"
		}
		return "done being busy", "idle"
	case "tool": // runs a tool for a while; queued text joins this turn
		a.mu.Lock()
		a.absorb = true
		a.mu.Unlock()
		call := id("c")
		a.call(map[string]any{"what": "tool", "turn": turn, "tool": "sleep", "call": call, "command": "sleep " + rest})
		if !wait() {
			return "", "stopped"
		}
		a.call(map[string]any{"what": "tool-done", "turn": turn, "tool": "sleep", "call": call, "command": "sleep " + rest})
		return "tool finished", "idle"
	case "ask": // wants to run a command
		if a.auto || a.permission(turn, rest, stop) {
			out, _ := exec.Command("sh", "-c", rest).CombinedOutput()
			return "allowed: " + strings.TrimSpace(string(out)), "idle"
		}
		return "not allowed", "idle"
	case "question":
		q := json.RawMessage(`[{"question":"Tea or coffee?","options":[{"label":"Tea"},{"label":"Coffee"}]}]`)
		out := a.call(map[string]any{"what": "ask", "turn": turn, "text": "Tea or coffee?", "questions": q})
		var got struct{ Answers map[string]string }
		json.Unmarshal(out, &got)
		return "you chose " + got.Answers["Tea or coffee?"], "idle"
	case "crash":
		os.Exit(3)
	case "logout":
		return "", "no-login"
	case "background":
		a.mu.Lock()
		a.background++
		a.mu.Unlock()
		go func() {
			time.Sleep(time.Duration(seconds * float64(time.Second)))
			a.mu.Lock()
			a.background--
			a.mu.Unlock()
			a.call(map[string]any{"what": "idle", "text": "", "turn": id("t")})
		}()
		return "started something", "idle"
	case "recall": // proves what the conversation holds
		data, _ := os.ReadFile(a.talk)
		var all []string
		for _, l := range strings.Split(string(data), "\n") {
			var s said
			if json.Unmarshal([]byte(l), &s) == nil && s.Who == "person" {
				all = append(all, body(s.Text))
			}
		}
		return "you said: " + strings.Join(all, "; "), "idle"
	case "env":
		return "env: " + os.Getenv(rest), "idle"
	case "long":
		return strings.Repeat("ø", 40_000), "idle"
	}
	return "heard: " + b, "idle"
}

// permission shows the dialog and asks the hook at the same time. The first to decide wins.
func (a *agent) permission(turn, command string, stop chan struct{}) bool {
	a.mu.Lock()
	a.dialog = command
	a.mu.Unlock()
	a.draw()
	defer func() {
		a.mu.Lock()
		a.dialog = ""
		a.mu.Unlock()
		a.draw()
	}()
	in, _ := json.Marshal(map[string]any{"what": "ask", "session": a.id, "talk": a.talk, "turn": turn, "tool": "shell", "command": command})
	c := exec.Command("sh", "-c", "exec "+a.hook)
	c.Stdin = bytes.NewReader(in)
	var out bytes.Buffer
	c.Stdout = &out
	if c.Start() != nil {
		return <-a.decide
	}
	done := make(chan bool, 1)
	go func() { c.Wait(); done <- true }()
	for {
		select {
		case <-done:
			var got struct{ Decision string }
			json.Unmarshal(out.Bytes(), &got)
			if got.Decision == "" { // no decision: only the dialog is left
				done = nil
				continue
			}
			return got.Decision == "allow"
		case yes := <-a.decide:
			c.Process.Kill()
			return yes
		case <-stop:
			c.Process.Kill()
			return false
		}
	}
}
