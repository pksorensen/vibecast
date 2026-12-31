package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pksorensen/vibecast/internal/util"
)

// codexThread runs Codex in a session of `vibecast acp`. Checked against 0.170.0.
//
// Codex names a conversation itself, and says so with the first message. Its transcript tells
// everything about a turn, also how it ended, so the hooks are only for what the transcript cannot
// do: the name, the early sign that a message was taken, and permissions.
type codexThread struct{}

func (codexThread) Kind() Kind                     { return KindCodex }
func (codexThread) BinaryName() string             { return "codex" }
func (codexThread) Models() []Model                { return nil } // depends on the account and the provider
func (codexThread) NewSessionID() string           { return "" }
func (codexThread) ResumeCommand(id string) string { return "codex resume " + id }
func (codexThread) Attach(rt Runtime) Session      { return &terminalSession{rt: rt, d: codexDialect{}} }

func codexHome() string {
	if d := os.Getenv("CODEX_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}

var (
	codexVersion  = regexp.MustCompile(`(\d+)\.(\d+)\.\d+\S*`)
	codexProvider = regexp.MustCompile(`(?m)^\s*model_provider\s*=`)
)

const codexOldest = 170 // of 0.x: older ones are not known to have the hooks and the transcript rows

func (codexThread) Preflight(ctx context.Context, bin string) (Readiness, error) {
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return Readiness{}, fmt.Errorf("codex --version: %w", err)
	}
	r := Readiness{Ready: true}
	v := codexVersion.FindStringSubmatch(string(out))
	if v == nil {
		return r, fmt.Errorf("codex --version says %q", clip(string(out), 80))
	}
	r.Version = v[0]
	major, _ := strconv.Atoi(v[1])
	if minor, _ := strconv.Atoi(v[2]); major == 0 && minor < codexOldest {
		return r, fmt.Errorf("version %s is too old, 0.%d is needed", r.Version, codexOldest)
	}
	// The answer is the exit code. The output may name the account, so it stays here.
	err = exec.CommandContext(ctx, bin, "login", "status").Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && ctx.Err() == nil {
		// Another provider than OpenAI has a key of its own, which this command knows nothing about.
		config, _ := os.ReadFile(filepath.Join(codexHome(), "config.toml"))
		if !codexProvider.Match(config) {
			r.Ready, r.Reason = false, "not signed in: run codex on the machine and sign in"
		}
		return r, nil
	}
	return r, err
}

// Plan gives codex its hooks on the command line, so none of the user's files are touched. What the
// sandbox lets it do without asking stays the user's own choice.
func (codexThread) Plan(bin string, in ThreadLaunch) ([]string, error) {
	if in.Auto {
		return nil, errors.New("codex cannot run without asking yet")
	}
	argv := []string{bin}
	if in.Resume {
		if !util.IsUUID(in.SessionID) {
			return nil, fmt.Errorf("%w: %q is not a codex session id", ErrSessionNotFound, in.SessionID)
		}
		argv = append(argv, "resume", in.SessionID)
	} else if in.SessionID != "" {
		return nil, errors.New("codex chooses the id of a new session itself")
	}
	command, err := json.Marshal(in.Hook) // a JSON string is a TOML string too
	if err != nil {
		return nil, err
	}
	var hooks []string
	for _, name := range []string{"SessionStart", "UserPromptSubmit", "PermissionRequest"} {
		hooks = append(hooks, "-c", fmt.Sprintf(`hooks.%s=[{hooks=[{type="command",command=%s,timeout=%d}]}]`, name, command, int(in.HookLimit.Seconds())))
	}
	trust, err := codexTrust(bin, hooks)
	if err != nil {
		return nil, fmt.Errorf("codex cannot be given its hooks: %w", err)
	}
	argv = append(append(argv, hooks...), "-c", trust,
		"-c", "check_for_update_on_startup=false", // it would open with "Update now" selected
		"--ask-for-approval", "on-request")
	if in.Model != "" {
		argv = append(argv, "--model", in.Model)
	}
	if in.Effort != "" {
		argv = append(argv, "-c", fmt.Sprintf("model_reasoning_effort=%q", in.Effort))
	}
	if in.Prompt != "" {
		argv = append(argv, "--", in.Prompt)
	}
	return argv, nil
}

// codexTrust returns the setting that lets codex run exactly these hooks for this launch. Codex knows a
// hook that a person has approved by its hash, and says what the hash is. Hooks from the person or the
// repository keep the approval they have or lack. (--dangerously-bypass-hook-trust would run those too.)
func codexTrust(bin string, hooks []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append([]string{"app-server"}, hooks...)...)
	cmd.WaitDelay = time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	defer func() { cancel(); in.Close(); cmd.Wait() }()
	fmt.Fprintln(in, `{"id":1,"method":"initialize","params":{"clientInfo":{"name":"vibecast","version":"1"}}}`)
	fmt.Fprintln(in, `{"method":"initialized"}`)
	fmt.Fprintln(in, `{"id":2,"method":"hooks/list","params":{"cwds":["/"]}}`)
	for lines := json.NewDecoder(out); ; {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Error  json.RawMessage `json:"error"`
			Result struct {
				Data []struct {
					Hooks []struct {
						Key, Source, CurrentHash string
					} `json:"hooks"`
				} `json:"data"`
			} `json:"result"`
		}
		if err := lines.Decode(&m); err != nil {
			return "", fmt.Errorf("no list of hooks: %w", err)
		}
		if len(m.Error) > 0 {
			return "", fmt.Errorf("no list of hooks: %s", clip(string(m.Error), 200))
		}
		if string(m.ID) != "2" {
			continue
		}
		var state []string
		for _, d := range m.Result.Data {
			for _, h := range d.Hooks {
				if h.Source == "sessionFlags" {
					state = append(state, fmt.Sprintf("%q={trusted_hash=%q}", h.Key, h.CurrentHash))
				}
			}
		}
		if want := len(hooks) / 2; len(state) != want {
			return "", fmt.Errorf("codex lists %d of our %d hooks", len(state), want)
		}
		return "hooks.state={" + strings.Join(state, ",") + "}", nil
	}
}

// Environ drops what a surrounding codex session leaves behind. A thread gets nothing of what belongs
// to pks, but this one is the key codex needs when `pks codex` provides its model.
func (codexThread) Environ(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "CODEX_THREAD_ID", "CODEX_CI", "CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED", "CODEX_INTERNAL_ORIGINATOR_OVERRIDE":
			continue
		}
		out = append(out, kv)
	}
	if v := os.Getenv("PKS_CODEX_TOKEN"); v != "" {
		out = append(out, "PKS_CODEX_TOKEN="+v)
	}
	return out
}

func (codexThread) SessionFile(id string) (string, error) {
	if !util.IsUUID(id) {
		return "", nil
	}
	found, err := filepath.Glob(filepath.Join(codexHome(), "sessions", "*", "*", "*", "rollout-*-"+id+".jsonl"))
	if err != nil || len(found) == 0 {
		return "", err
	}
	return found[0], nil
}

// OpenBy finds who holds the lock codex keeps on a conversation it writes to.
func (codexThread) OpenBy(id string) int {
	if !util.IsUUID(id) {
		return 0
	}
	var st syscall.Stat_t
	lock := filepath.Join(codexHome(), "thread-writer-locks", id+".lock")
	if syscall.Stat(lock, &st) == nil {
		// Another disk can have a lock on a file with the same number.
		if pid := lockedBy(st.Ino); pid != 0 && hasOpen(pid, st) {
			return pid
		}
	}
	return openWith(id, "resume")
}

// hasOpen says whether a process has the file open. One that cannot be looked into counts as having it.
func hasOpen(pid int, file syscall.Stat_t) bool {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	fds, err := os.ReadDir(dir)
	if err != nil {
		return true
	}
	for _, fd := range fds {
		var st syscall.Stat_t
		if syscall.Stat(filepath.Join(dir, fd.Name()), &st) == nil && st.Ino == file.Ino && st.Dev == file.Dev {
			return true
		}
	}
	return false
}

// lockedBy reads the kernel's list of file locks. A line is
// "1: FLOCK ADVISORY WRITE 4711 09:02:123456 0 EOF", with the inode last in the sixth field.
func lockedBy(inode uint64) int {
	f, err := os.Open("/proc/locks")
	if err != nil {
		return 0
	}
	defer f.Close()
	for lines := bufio.NewScanner(f); lines.Scan(); {
		w := strings.Fields(lines.Text())
		if len(w) < 6 || w[1] == "->" || !strings.HasSuffix(w[5], ":"+strconv.FormatUint(inode, 10)) {
			continue
		}
		if pid, _ := strconv.Atoi(w[4]); pid > 0 {
			return pid
		}
	}
	return 0
}

// ── Hooks ────────────────────────────────────────────────────────────────────

type codexHook struct {
	Event      string          `json:"hook_event_name"`
	SessionID  string          `json:"session_id"`
	Transcript string          `json:"transcript_path"`
	TurnID     string          `json:"turn_id"`
	AgentID    string          `json:"agent_id"`
	Source     string          `json:"source"`
	Prompt     string          `json:"prompt"`
	ToolName   string          `json:"tool_name"`
	ToolInput  json.RawMessage `json:"tool_input"`
}

// HookRequest has no tool id: codex does not say which call it asks about.
func (codexThread) HookRequest(raw []byte) *Request {
	var h codexHook
	if json.Unmarshal(raw, &h) != nil || h.Event != "PermissionRequest" {
		return nil
	}
	return &Request{Kind: "permission", Title: h.ToolName, Detail: codexSummary(h.ToolName, h.ToolInput), Input: h.ToolInput, Agent: h.AgentID}
}

func (codexThread) HookAnswer(_ []byte, a Answer) ([]byte, error) {
	d := map[string]any{"behavior": "allow"}
	if a.Decision != "allow" {
		d = map[string]any{"behavior": "deny", "message": "The person said no."}
		if a.Reason != "" {
			d["message"] = "The person said no: " + a.Reason
		}
	}
	return json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PermissionRequest", "decision": d}})
}

type codexDialect struct{}

func (codexDialect) hook(raw []byte) (events []Event, transcript string, final string) {
	var h codexHook
	if json.Unmarshal(raw, &h) != nil {
		return nil, "", ""
	}
	turn := Event{Type: EventTurn, TurnID: h.TurnID, Agent: h.AgentID}
	if h.AgentID != "" { // a subagent has a conversation of its own, which is not ours to follow
		return []Event{turn}, "", ""
	}
	if h.Transcript == "" {
		return nil, "", "" // a side conversation (/side), which codex keeps nowhere
	}
	switch h.Event {
	case "SessionStart":
		return []Event{{Type: EventSession, Session: h.SessionID, Reason: h.Source}}, h.Transcript, ""
	case "UserPromptSubmit":
		turn.Origin = "terminal"
		if keys := FindKeys(h.Prompt); len(keys) > 0 {
			turn.Origin = "message"
			return []Event{turn, {Type: EventSubmitted, TurnID: h.TurnID, Keys: keys}}, h.Transcript, ""
		}
	}
	return []Event{turn}, h.Transcript, ""
}

// ── Transcript ───────────────────────────────────────────────────────────────

// codexTools gives a tool in the transcript the name it has in the hooks.
var codexTools = map[string]string{"exec_command": "Bash", "shell": "Bash", "shell_command": "Bash", "local_shell": "Bash"}

func codexTool(id, name string, input json.RawMessage) Tool {
	if n := codexTools[name]; n != "" {
		name = n
	}
	t := Tool{ID: id, Class: "other", Name: name, Summary: codexSummary(name, input)}
	switch {
	case name == "Bash":
		t.Class = "shell"
	case name == "apply_patch":
		t.Class = "edit"
	case name == "view_image":
		t.Class = "read"
	case strings.HasPrefix(name, "web_"):
		t.Class = "web"
	case strings.HasPrefix(name, "mcp__"):
		t.Class = "mcp"
	case strings.HasSuffix(name, "_agent"):
		t.Class = "agent"
	}
	return t
}

var codexPatched = regexp.MustCompile(`(?m)^\*\*\* (?:Add|Update|Delete) File: (.+)$`)

func codexSummary(name string, input json.RawMessage) string {
	var text string
	var in map[string]json.RawMessage
	if json.Unmarshal(input, &text) == nil {
		input = json.RawMessage(text) // arguments are JSON in a string; a patch is only text
	}
	if json.Unmarshal(input, &in) == nil {
		text = compactJSON(input)
		for _, k := range []string{"command", "cmd", "path", "query", "url", "message"} {
			var s string
			var words []string
			if json.Unmarshal(in[k], &s) == nil && s != "" {
				text = s
				break
			} else if json.Unmarshal(in[k], &words) == nil && len(words) > 0 {
				text = strings.Join(words, " ")
				break
			}
		}
	}
	if name == "apply_patch" {
		var files []string
		for _, m := range codexPatched.FindAllStringSubmatch(text, -1) {
			files = append(files, strings.TrimSpace(m[1]))
		}
		if len(files) > 0 {
			return strings.Join(files, ", ")
		}
	}
	return text
}

func (codexDialect) row(line []byte) row {
	var r struct {
		Timestamp time.Time `json:"timestamp"`
		Type      string    `json:"type"`
		Payload   struct {
			Type      string          `json:"type"`
			TurnID    string          `json:"turn_id"`
			Name      string          `json:"name"`
			Namespace string          `json:"namespace"`
			Arguments json.RawMessage `json:"arguments"`
			Input     json.RawMessage `json:"input"`
			CallID    string          `json:"call_id"`
			Output    json.RawMessage `json:"output"`
			Item      json.RawMessage `json:"item"`
			Error     *struct {
				Message string          `json:"message"`
				Info    json.RawMessage `json:"codex_error_info"`
			} `json:"error"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &r) != nil {
		return row{}
	}
	p := r.Payload
	out := row{time: r.Timestamp}
	switch r.Type + "/" + p.Type {
	case "event_msg/item_completed":
		out.turn = p.TurnID
		codexItem(p.Item, &out)
	case "event_msg/task_complete":
		out.turn, out.outcome = p.TurnID, "completed"
		if p.Error != nil {
			out.outcome, out.reason = "failed", clip(p.Error.Message, 300)
			out.login = codexRefused.Match(p.Error.Info)
		}
	case "event_msg/turn_aborted":
		out.turn, out.outcome = p.TurnID, "interrupted"
	case "response_item/function_call", "response_item/custom_tool_call":
		input := p.Arguments
		if len(input) == 0 {
			input = p.Input
		}
		if p.Name != "write_stdin" { // it looks after a command that is shown already
			name := p.Name
			if strings.HasPrefix(p.Namespace, "mcp__") {
				name = p.Namespace + name
			}
			out.began = []Tool{codexTool(p.CallID, name, input)}
		}
	case "response_item/function_call_output", "response_item/custom_tool_call_output":
		// Most calls have ended already, with their item. A call that was refused has none, and
		// neither has a command that the sandbox stopped.
		if ok, ended := codexOutput(p.Output); ended {
			out.ended = []Tool{{ID: p.CallID, OK: ok}}
		}
	}
	return out
}

var codexRefused = regexp.MustCompile(`unauthorized|"http_status_code":\s*401\b`)

var codexExit = regexp.MustCompile(`(?m)^(?:Process exited with code|Exit code:) (\d+)$`)

// codexOutput says how a call went by what the model was told about it, and if it has ended at all.
func codexOutput(raw json.RawMessage) (ok, ended bool) {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return true, true // pictures and the like
	}
	head, _, _ := strings.Cut(text, "\nOutput:\n") // the rest is the command's own words
	switch m := codexExit.FindStringSubmatch(head); {
	case m != nil:
		return m[1] == "0", true
	case strings.Contains(head, "\nProcess running with session ID"):
		return false, false // its item comes when it ends
	case strings.HasSuffix(head, "\naborted by user"):
		return false, false // it was stopped, and did not fail
	}
	return !strings.HasPrefix(head, "exec_command failed") && !strings.HasPrefix(head, "apply_patch verification failed"), true
}

// codexItem reads a finished item. These rows come once each. The "message" rows beside them also
// hold what codex itself tells the model.
func codexItem(raw json.RawMessage, out *row) {
	var i struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Status  string                     `json:"status"`
		Command []string                   `json:"command"`
		Changes map[string]json.RawMessage `json:"changes"`
		Server  string                     `json:"server"`
		Tool    string                     `json:"tool"`
		Query   string                     `json:"query"`
	}
	if json.Unmarshal(raw, &i) != nil {
		return
	}
	var texts []string
	for _, c := range i.Content {
		if c.Text != "" {
			texts = append(texts, c.Text)
		}
	}
	text := strings.TrimSpace(strings.Join(texts, "\n"))
	// The name and summary are for a call whose beginning is not in the transcript.
	tool := Tool{ID: i.ID, OK: i.Status == "completed" || i.Status == ""}
	switch i.Type {
	case "UserMessage":
		out.id, out.prompt, out.keys, out.origin = i.ID, text, FindKeys(text), "terminal"
		if len(out.keys) > 0 {
			out.origin = "message"
		}
		return
	case "AgentMessage":
		out.id, out.text = i.ID, text
		return
	case "CommandExecution":
		tool.Class, tool.Name = "shell", "Bash"
		if len(i.Command) > 0 {
			tool.Summary = i.Command[len(i.Command)-1]
		}
	case "FileChange":
		tool.Class, tool.Name = "edit", "apply_patch"
		tool.Summary = strings.Join(sortedKeys(i.Changes), ", ")
	case "McpToolCall":
		tool.Class, tool.Name = "mcp", "mcp__"+i.Server+"__"+i.Tool
	case "WebSearch":
		tool.Class, tool.Name, tool.Summary = "web", "web_search", i.Query
	default:
		return
	}
	out.ended = []Tool{tool}
}

// ── Screen ───────────────────────────────────────────────────────────────────

var (
	// The box starts with a bold "›" whose style ends before the space. In a dialog and in what was
	// said earlier the space has the style of the arrow.
	codexBox    = regexp.MustCompile("^(?:\x1b\\[[0-9;]*m)*›\x1b\\[0m((?:\x1b\\[[0-9;]*m)*) ")
	codexEmpty  = regexp.MustCompile("^(?:\x1b\\[[0-9;]*m)*\x1b\\[(?:0;)?2m") // the hint in an empty box is dim
	codexSide   = regexp.MustCompile(`(?m) · Side from .* to close`)
	codexChoice = regexp.MustCompile(`(?m)^\s*› 1\. (.*)$`)
)

func (codexDialect) screen(capture string) screen {
	lines := strings.Split(capture, "\n")
	if codexSide.MatchString(ansiCode.ReplaceAllString(strings.Join(lines[max(0, len(lines)-6):], "\n"), "")) {
		return screen{blocked: "a side conversation is open in codex: close it with Ctrl-c"}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		at := codexBox.FindStringIndex(lines[i])
		if at == nil {
			continue
		}
		if rest := lines[i][at[1]:]; codexEmpty.MatchString(rest) {
			return screen{input: true}
		}
		// What is below the text is the program's, but it stands still like the text does.
		draft := strings.TrimSpace(ansiCode.ReplaceAllString(strings.Join(lines[i:], "\n"), ""))
		return screen{input: true, draft: draft}
	}
	plain := ansiCode.ReplaceAllString(capture, "")
	switch m := codexChoice.FindStringSubmatch(plain); {
	case strings.Contains(plain, "Sign in with ChatGPT"):
		return screen{blocked: "codex is not signed in"}
	case m != nil:
		return screen{blocked: fmt.Sprintf("codex asks a question, and its first answer is %q", clip(m[1], 80))}
	}
	return screen{}
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
