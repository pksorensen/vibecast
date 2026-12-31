package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/pksorensen/vibecast/internal/util"
)

// fakeThread runs tools/fake-agent, a terminal program for tests. It has the same traps as a
// real agent (a queue that is not the conversation, "!" and "/" at the start of its input, a
// dialog that Enter approves) and none of claude's names or formats.
type fakeThread struct{}

func (fakeThread) Kind() Kind                     { return KindFake }
func (fakeThread) BinaryName() string             { return "vibecast-fake-agent" }
func (fakeThread) Models() []Model                { return fakeModels }
func (fakeThread) Environ(env []string) []string  { return env }
func (fakeThread) ResumeCommand(id string) string { return "vibecast-fake-agent --resume " + id }
func (fakeThread) OpenBy(id string) int           { return openWith(id, "--resume", "--new") }
func (fakeThread) Attach(rt Runtime) Session      { return &terminalSession{rt: rt, d: fakeDialect{}} }

// One model with an effort setting and one without.
var fakeModels = []Model{
	{ID: "fake-large", Label: "Fake Large", Efforts: []string{"low", "high"}, DefaultEffort: "low"},
	{ID: "fake-small", Label: "Fake Small", Efforts: []string{}},
}

func fakeHome() string {
	if d := os.Getenv("FAKE_AGENT_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".vibecast-fake-agent")
}

// NewSessionID is "" when the test wants an agent that names its conversations itself.
func (fakeThread) NewSessionID() string {
	if _, err := os.Stat(filepath.Join(fakeHome(), "names-itself")); err == nil {
		return ""
	}
	return "fake-" + util.GenerateUUIDv4()
}

func (fakeThread) Preflight(ctx context.Context, bin string) (Readiness, error) {
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return Readiness{}, fmt.Errorf("fake agent: %w", err)
	}
	r := Readiness{Version: strings.TrimSpace(string(out)), Ready: true}
	var exit *exec.ExitError
	if err = exec.CommandContext(ctx, bin, "login").Run(); errors.As(err, &exit) && ctx.Err() == nil {
		r.Ready, r.Reason = false, "not signed in"
		return r, nil
	}
	return r, err
}

func (fakeThread) SessionFile(id string) (string, error) {
	if id == "" || strings.ContainsAny(id, "/.") {
		return "", nil
	}
	path := filepath.Join(fakeHome(), id+".talk")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	return path, nil
}

func (fakeThread) Plan(bin string, in ThreadLaunch) ([]string, error) {
	argv := []string{bin, "--hook", in.Hook}
	if in.Auto {
		argv = append(argv, "--auto")
	}
	if in.Resume {
		argv = append(argv, "--resume", in.SessionID)
	} else if in.SessionID != "" {
		argv = append(argv, "--new", in.SessionID)
	}
	if in.Prompt != "" {
		argv = append(argv, "--", in.Prompt)
	}
	return argv, nil
}

type fakeHook struct {
	What       string          `json:"what"`
	Session    string          `json:"session"`
	Talk       string          `json:"talk"`
	Turn       string          `json:"turn"`
	Text       string          `json:"text"`
	Tool       string          `json:"tool"`
	Call       string          `json:"call"`
	Command    string          `json:"command"`
	Questions  json.RawMessage `json:"questions"`
	Background int             `json:"background"`
	Failed     bool            `json:"failed"`
	Helper     string          `json:"helper"` // a subagent did this
}

func (fakeThread) HookRequest(raw []byte) *Request {
	var h fakeHook
	if json.Unmarshal(raw, &h) != nil || h.What != "ask" {
		return nil
	}
	if h.Questions != nil {
		return &Request{Kind: "question", Title: h.Text, Detail: h.Text, Options: h.Questions, ToolID: h.Call, Agent: h.Helper}
	}
	input, _ := json.Marshal(map[string]string{"command": h.Command})
	return &Request{Kind: "permission", Title: h.Tool, Detail: h.Command, Input: input, ToolID: h.Call, Agent: h.Helper}
}

func (fakeThread) HookAnswer(_ []byte, a Answer) ([]byte, error) { return json.Marshal(a) }

type fakeDialect struct{}

func (fakeDialect) hook(raw []byte) (events []Event, transcript string, final string) {
	var h fakeHook
	if json.Unmarshal(raw, &h) != nil {
		return nil, "", ""
	}
	defer func() {
		for i := range events {
			events[i].Agent = h.Helper
		}
	}()
	turn := Event{Type: EventTurn, TurnID: h.Turn}
	ended := Event{Type: EventTurnEnded, TurnID: h.Turn, Text: h.Text}
	tool := &Tool{ID: h.Call, Class: "shell", Name: h.Tool, Summary: h.Command, OK: !h.Failed}
	switch h.What {
	case "hello":
		return []Event{{Type: EventSession, Session: h.Session, Reason: h.Text}}, h.Talk, ""
	case "submit":
		turn.Origin = "terminal"
		if keys := FindKeys(h.Text); len(keys) > 0 {
			turn.Origin = "message"
			return []Event{turn, {Type: EventSubmitted, TurnID: h.Turn, Keys: keys}}, h.Talk, ""
		}
		return []Event{turn}, h.Talk, ""
	case "tool":
		return []Event{turn, {Type: EventToolStarted, TurnID: h.Turn, Tool: tool}}, h.Talk, ""
	case "tool-done":
		return []Event{turn, {Type: EventToolEnded, TurnID: h.Turn, Tool: tool}}, h.Talk, ""
	case "ask":
		return []Event{turn}, h.Talk, ""
	case "idle":
		ended.Outcome = "completed"
		return []Event{turn, ended, {Type: EventBackground, Count: h.Background}}, h.Talk, h.Text
	case "stopped":
		ended.Outcome = "interrupted"
		return []Event{turn, ended}, h.Talk, ""
	case "no-login":
		ended.Outcome, ended.Reason = "failed", "signed out"
		return []Event{turn, ended, {Type: EventLogin, Reason: "signed out"}}, h.Talk, ""
	}
	return nil, h.Talk, ""
}

func (fakeDialect) row(line []byte) row {
	var r struct {
		At                              time.Time
		Who, Text, Turn, ID, Call, Tool string
		OK                              bool
	}
	if json.Unmarshal(line, &r) != nil {
		return row{}
	}
	switch r.Who {
	case "person":
		out := row{time: r.At, turn: r.Turn, origin: "terminal", keys: FindKeys(r.Text), id: r.ID, prompt: r.Text}
		if len(out.keys) > 0 {
			out.origin = "message"
		}
		return out
	case "agent":
		return row{time: r.At, text: r.Text, id: r.ID}
	case "tool":
		return row{time: r.At, began: []Tool{{ID: r.Call, Class: "shell", Name: r.Tool, Summary: r.Text}}}
	case "tool-done":
		return row{time: r.At, ended: []Tool{{ID: r.Call, OK: r.OK}}}
	}
	return row{} // "queue" is not the conversation
}

var fakeBox = regexp.MustCompile(`(?s)(?:^|\n)=== type ===\n(.*?)\n=== end ===`)

func (fakeDialect) screen(capture string) screen {
	plain := ansiCode.ReplaceAllString(capture, "")
	if strings.Contains(plain, "TRUST THIS PLACE?") {
		return screen{blocked: "the fake agent wants to be told to trust this folder"}
	}
	if m := fakeBox.FindStringSubmatch(plain); m != nil {
		return screen{input: true, draft: strings.TrimSpace(m[1])}
	}
	return screen{}
}
