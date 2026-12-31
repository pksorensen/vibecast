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
	"strconv"
	"strings"
	"time"

	"github.com/pksorensen/vibecast/internal/util"
)

// claudeThread runs Claude Code in a thread. Checked against 2.1.358.
type claudeThread struct{}

func (claudeThread) Kind() Kind                     { return KindClaude }
func (claudeThread) BinaryName() string             { return "claude" }
func (claudeThread) Models() []Model                { return claudeModels }
func (claudeThread) NewSessionID() string           { return util.GenerateUUIDv4() }
func (claudeThread) ResumeCommand(id string) string { return "claude --resume " + id }

func (claudeThread) Preflight(ctx context.Context, bin string) (Readiness, error) {
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return Readiness{}, fmt.Errorf("claude --version: %w", err)
	}
	r := Readiness{Ready: true}
	if f := strings.Fields(string(out)); len(f) > 0 {
		r.Version = f[0]
	}
	// The answer is the exit code. The output names the account, so it stays here.
	err = exec.CommandContext(ctx, bin, "auth", "status").Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && ctx.Err() == nil {
		r.Ready, r.Reason = false, "not signed in: run claude on the machine and sign in"
		return r, nil
	}
	return r, err
}

func (claudeThread) Plan(bin string, in ThreadLaunch) ([]string, error) {
	if !util.IsUUID(in.SessionID) {
		return nil, fmt.Errorf("%w: %q is not a claude session id", ErrSessionNotFound, in.SessionID)
	}
	hook := []any{map[string]any{"type": "command", "command": in.Hook, "timeout": int(in.HookLimit.Seconds())}}
	hooks := map[string]any{}
	for _, name := range []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure",
		"PermissionRequest", "Stop", "StopFailure", "Interrupt"} {
		hooks[name] = []any{map[string]any{"hooks": hook}}
	}
	settings := filepath.Join(in.Dir, "settings.json")
	if err := WriteJSON(settings, map[string]any{"hooks": hooks}); err != nil {
		return nil, err
	}

	mode := "manual"
	if in.Auto {
		mode = "auto"
	}
	// --add-dir takes several values, so another flag has to follow it.
	argv := []string{bin, "--add-dir", in.Files, "--settings", settings, "--permission-mode", mode}
	if in.Model != "" {
		argv = append(argv, "--model", in.Model)
	}
	if in.Effort != "" {
		argv = append(argv, "--effort", in.Effort)
	}
	if in.Resume {
		argv = append(argv, "--resume", in.SessionID)
	} else {
		argv = append(argv, "--session-id", in.SessionID)
	}
	if in.Prompt != "" {
		argv = append(argv, "--", in.Prompt)
	}
	return argv, nil
}

// Environ drops what a surrounding claude session leaves behind; the rest of its variables are
// the user's own configuration.
func (claudeThread) Environ(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "CLAUDECODE", "CLAUDE_PID", "CLAUDE_EFFORT", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_EXECPATH", "CLAUDE_CODE_SSE_PORT", "DISABLE_AUTOUPDATER":
			continue
		}
		if strings.HasPrefix(name, "CLAUDE_CODE_SESSION") || strings.HasPrefix(name, "CLAUDE_CODE_CHILD") ||
			strings.HasPrefix(name, "CLAUDE_CODE_MESSAGING") || strings.HasPrefix(name, "CLAUDE_CODE_STARTER") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "DISABLE_AUTOUPDATER=1")
}

func claudeHome() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

func (claudeThread) SessionFile(id string) (string, error) {
	if !util.IsUUID(id) {
		return "", nil
	}
	found, err := filepath.Glob(filepath.Join(claudeHome(), "projects", "*", id+".jsonl"))
	if err != nil || len(found) == 0 {
		return "", err
	}
	return found[0], nil
}

func (claudeThread) OpenBy(id string) int {
	files, _ := filepath.Glob(filepath.Join(claudeHome(), "sessions", "*.json"))
	for _, f := range files {
		var s struct {
			Pid       int    `json:"pid"`
			SessionID string `json:"sessionId"`
			ProcStart string `json:"procStart"`
		}
		if ReadJSON(f, &s) != nil || s.SessionID != id {
			continue
		}
		if t, ok := startTime(s.Pid); ok && (s.ProcStart == "" || s.ProcStart == strconv.FormatInt(t, 10)) {
			return s.Pid
		}
	}
	return openWith(id, "--resume", "-r", "--session-id")
}

func (claudeThread) Attach(rt Runtime) Session {
	return &terminalSession{rt: rt, d: claudeDialect{}}
}

// ── Hooks ────────────────────────────────────────────────────────────────────

type claudeHook struct {
	Event      string          `json:"hook_event_name"`
	SessionID  string          `json:"session_id"`
	Transcript string          `json:"transcript_path"`
	PromptID   string          `json:"prompt_id"`
	AgentID    string          `json:"agent_id"`
	Source     string          `json:"source"`
	Prompt     string          `json:"prompt"`
	ToolName   string          `json:"tool_name"`
	ToolInput  json.RawMessage `json:"tool_input"`
	ToolUseID  string          `json:"tool_use_id"`
	Last       string          `json:"last_assistant_message"`
	Error      json.RawMessage `json:"error"`
	Background []struct {
		Status string `json:"status"`
	} `json:"background_tasks"`
	Crons []json.RawMessage `json:"session_crons"`
}

const claudeQuestionTool = "AskUserQuestion"

func (claudeThread) HookRequest(raw []byte) *Request {
	var h claudeHook
	if json.Unmarshal(raw, &h) != nil {
		return nil
	}
	switch {
	case h.Event == "PermissionRequest" && h.ToolName != claudeQuestionTool:
		return &Request{Kind: "permission", Title: h.ToolName, Detail: claudeToolSummary(h.ToolInput), Input: h.ToolInput, ToolID: h.ToolUseID, Agent: h.AgentID}
	case h.Event == "PreToolUse" && h.ToolName == claudeQuestionTool:
		var in struct {
			Questions json.RawMessage `json:"questions"`
		}
		var qs []Question
		if json.Unmarshal(h.ToolInput, &in) != nil || json.Unmarshal(in.Questions, &qs) != nil || len(qs) == 0 {
			return nil
		}
		var texts []string
		for _, q := range qs {
			texts = append(texts, q.Question)
		}
		return &Request{Kind: "question", Title: clip(texts[0], 200), Detail: strings.Join(texts, "\n"), Options: in.Questions, ToolID: h.ToolUseID, Agent: h.AgentID}
	}
	return nil
}

func (claudeThread) HookAnswer(raw []byte, a Answer) ([]byte, error) {
	var h claudeHook
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, err
	}
	out := map[string]any{"hookEventName": h.Event}
	switch h.Event {
	case "PermissionRequest":
		d := map[string]any{"behavior": "deny"}
		if a.Decision == "allow" {
			d["behavior"] = "allow"
		} else {
			d["message"] = "The person said no."
			if a.Reason != "" {
				d["message"] = "The person said no: " + a.Reason
			}
		}
		out["decision"] = d
	case "PreToolUse":
		if a.Decision == AskInText {
			out["permissionDecision"], out["permissionDecisionReason"] = "deny", a.Reason
			break
		}
		if a.Decision == "deny" {
			out["permissionDecision"] = "deny"
			out["permissionDecisionReason"] = strings.TrimSpace("The person did not want to answer. " + a.Reason)
			break
		}
		var input map[string]json.RawMessage
		if err := json.Unmarshal(h.ToolInput, &input); err != nil {
			return nil, err
		}
		input["answers"] = a.Answers
		out["permissionDecision"], out["updatedInput"] = "allow", input
	default:
		return nil, fmt.Errorf("%s asks nothing", h.Event)
	}
	return json.Marshal(map[string]any{"hookSpecificOutput": out})
}

type claudeDialect struct{}

func (claudeDialect) hook(raw []byte) (events []Event, transcript string, final string) {
	var h claudeHook
	if json.Unmarshal(raw, &h) != nil {
		return nil, "", ""
	}
	defer func() {
		for i := range events {
			events[i].Agent = h.AgentID
		}
	}()
	turn := Event{Type: EventTurn, TurnID: h.PromptID}
	tool := &Tool{ID: h.ToolUseID, Class: claudeToolClass(h.ToolName), Name: h.ToolName, Summary: claudeToolSummary(h.ToolInput)}
	switch h.Event {
	case "SessionStart":
		return []Event{{Type: EventSession, Session: h.SessionID, Reason: h.Source}}, h.Transcript, ""
	case "UserPromptSubmit":
		keys := FindKeys(h.Prompt)
		turn.Origin = "terminal"
		if len(keys) == 0 {
			return []Event{turn}, h.Transcript, ""
		}
		turn.Origin = "message"
		return []Event{turn, {Type: EventSubmitted, TurnID: h.PromptID, Keys: keys}}, h.Transcript, ""
	case "PreToolUse":
		return []Event{turn, {Type: EventToolStarted, TurnID: h.PromptID, Tool: tool}}, h.Transcript, ""
	case "PostToolUse", "PostToolUseFailure":
		tool.OK = h.Event == "PostToolUse"
		return []Event{turn, {Type: EventToolEnded, TurnID: h.PromptID, Tool: tool}}, h.Transcript, ""
	case "PermissionRequest":
		return []Event{turn}, h.Transcript, ""
	case "Stop":
		count := len(h.Crons)
		for _, b := range h.Background {
			if b.Status == "" || b.Status == "running" || b.Status == "pending" {
				count++
			}
		}
		return []Event{turn,
			{Type: EventTurnEnded, TurnID: h.PromptID, Outcome: "completed", Text: h.Last},
			{Type: EventBackground, Count: count}}, h.Transcript, strings.TrimSpace(h.Last)
	case "StopFailure":
		reason := strings.Trim(compactJSON(h.Error), `"`)
		out := []Event{turn, {Type: EventTurnEnded, TurnID: h.PromptID, Outcome: "failed", Text: h.Last, Reason: reason}}
		if strings.Contains(reason, "authentication_failed") {
			out = append(out, Event{Type: EventLogin, Reason: "the agent's sign-in was refused"})
		}
		return out, h.Transcript, ""
	case "Interrupt":
		return []Event{turn, {Type: EventTurnEnded, TurnID: h.PromptID, Outcome: "interrupted"}}, h.Transcript, ""
	}
	return nil, h.Transcript, ""
}

func claudeToolClass(name string) string {
	switch name {
	case "Bash", "PowerShell", "Monitor":
		return "shell"
	case "Read", "Glob", "Grep", "LS":
		return "read"
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		return "edit"
	case "WebFetch", "WebSearch":
		return "web"
	case "Task", "Agent":
		return "agent"
	case claudeQuestionTool:
		return "question"
	}
	if strings.HasPrefix(name, "mcp__") {
		return "mcp"
	}
	return "other"
}

func claudeToolSummary(input json.RawMessage) string {
	var in map[string]json.RawMessage
	if json.Unmarshal(input, &in) != nil {
		return ""
	}
	for _, k := range []string{"command", "file_path", "notebook_path", "pattern", "url", "query", "plan", "path"} {
		var s string
		if json.Unmarshal(in[k], &s) == nil && s != "" {
			return s
		}
	}
	return compactJSON(input)
}

// ── Transcript ───────────────────────────────────────────────────────────────

func (claudeDialect) row(line []byte) row {
	var r struct {
		Type      string    `json:"type"`
		UUID      string    `json:"uuid"`
		Timestamp time.Time `json:"timestamp"`
		Sidechain bool      `json:"isSidechain"`
		Meta      bool      `json:"isMeta"`
		Summary   bool      `json:"isCompactSummary"`
		PromptID  string    `json:"promptId"`
		Origin    struct {
			Kind string `json:"kind"`
		} `json:"origin"`
		APIError bool `json:"isApiErrorMessage"`
		Message  struct {
			Model   string          `json:"model"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
		Attachment struct {
			Type   string          `json:"type"`
			Prompt json.RawMessage `json:"prompt"`
			Mode   string          `json:"commandMode"`
			Origin struct {
				Kind string `json:"kind"`
			} `json:"origin"`
		} `json:"attachment"`
	}
	if json.Unmarshal(line, &r) != nil || r.Sidechain || r.Summary {
		return row{}
	}
	switch r.Type {
	case "user":
		out := row{time: r.Timestamp, turn: r.PromptID, origin: "schedule", id: r.UUID, ended: claudeToolResults(r.Message.Content)}
		if !r.Meta {
			text := claudeText(r.Message.Content)
			out.keys = FindKeys(text)
			// Rows without an origin come from the program, a hook or another session, whatever they say.
			if len(out.keys) > 0 || r.Origin.Kind == "human" {
				out.prompt = claudePrompt(text)
			}
		}
		if len(out.keys) > 0 {
			out.origin = "message"
		} else if r.Origin.Kind == "human" {
			out.origin = "terminal"
		} else if r.Origin.Kind == "" {
			out.turn = "" // tool results, and what a resume writes about the turn it found broken off
		}
		return out
	case "assistant":
		if r.Message.Model == "<synthetic>" && !r.APIError {
			return row{} // filled in by the program, for instance after a broken turn
		}
		return row{time: r.Timestamp, text: strings.TrimSpace(claudeText(r.Message.Content)), id: r.UUID, began: claudeToolUses(r.Message.Content)}
	case "attachment":
		// A message sent during a turn. The "queue-operation" row before it only says that the
		// program has the message; a resumed session does not know it.
		if r.Attachment.Type == "queued_command" {
			text := claudeText(r.Attachment.Prompt)
			out := row{keys: FindKeys(text), id: r.UUID}
			if r.Attachment.Mode == "prompt" && (len(out.keys) > 0 || r.Attachment.Origin.Kind == "human") {
				out.prompt = claudePrompt(text)
			}
			return out
		}
	}
	return row{}
}

// Tags the program puts around a paste.
var claudePasteTag = regexp.MustCompile(`(?m)^</?pasted_content[^>\n]*>\n?`)

// claudePrompt returns what a person said, without what the program wrote around it.
func claudePrompt(text string) string {
	text = claudePasteTag.ReplaceAllString(text, "")
	for _, own := range []string{"<command-", "<local-command", "[Request interrupted"} {
		if strings.HasPrefix(strings.TrimSpace(text), own) {
			return ""
		}
	}
	return text
}

type claudeBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
}

func claudeToolUses(content json.RawMessage) []Tool {
	var blocks []claudeBlock
	_ = json.Unmarshal(content, &blocks)
	var out []Tool
	for _, b := range blocks {
		if b.Type == "tool_use" {
			out = append(out, Tool{ID: b.ID, Class: claudeToolClass(b.Name), Name: b.Name, Summary: claudeToolSummary(b.Input)})
		}
	}
	return out
}

func claudeToolResults(content json.RawMessage) []Tool {
	var blocks []claudeBlock
	_ = json.Unmarshal(content, &blocks)
	var out []Tool
	for _, b := range blocks {
		if b.Type == "tool_result" {
			out = append(out, Tool{ID: b.ToolUseID, OK: !b.IsError})
		}
	}
	return out
}

// claudeText joins the text blocks of a message. Tool results are not text blocks.
func claudeText(content json.RawMessage) string {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// ── Screen ───────────────────────────────────────────────────────────────────

var (
	ansiCode = regexp.MustCompile("\x1b\\[[0-9;:]*[A-Za-z]")
	// Suggestions in an empty box are drawn dim.
	claudeDim     = regexp.MustCompile("\x1b\\[2m[^\x1b]*(\x1b\\[(39|49)m[^\x1b]*)*")
	claudeBlocked = []struct{ text, reason string }{
		{"Trust this folder?", "claude has not been told to trust this folder"},
		{"Trust this repository?", "claude has not been told to trust this repository"},
		{"new MCP server", "claude asks which MCP servers in this folder to enable"},
		{"Allow external CLAUDE.md file imports?", "claude asks about imports outside this folder"},
	}
)

// screen finds the input box: a "❯" with a no-break space between two rules. Dialogs have a
// "❯" too, but with an ordinary space and no rules around it.
func (claudeDialect) screen(capture string) screen {
	for _, b := range claudeBlocked {
		if strings.Contains(capture, b.text) && strings.Contains(capture, " to confirm") || strings.Contains(capture, b.text) && strings.Contains(capture, "to select") {
			return screen{blocked: b.reason + ". Start claude there once and answer it"}
		}
	}
	lines := strings.Split(capture, "\n")
	rule := func(i int) bool {
		return i >= 0 && strings.HasPrefix(strings.TrimSpace(ansiCode.ReplaceAllString(lines[i], "")), "────────")
	}
	for i := len(lines) - 1; i > 0; i-- {
		if !strings.HasPrefix(ansiCode.ReplaceAllString(lines[i], ""), "❯\u00a0") || !rule(i-1) {
			continue
		}
		var draft []string
		for j := i; j < len(lines); j++ {
			if j > i && rule(j) {
				text := ansiCode.ReplaceAllString(claudeDim.ReplaceAllString(strings.Join(draft, "\n"), ""), "")
				return screen{input: true, draft: strings.TrimSpace(strings.TrimPrefix(text, "❯\u00a0"))}
			}
			draft = append(draft, lines[j])
		}
	}
	return screen{}
}
