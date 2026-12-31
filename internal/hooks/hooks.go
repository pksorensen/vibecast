package hooks

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/pksorensen/vibecast/internal/control"
	"github.com/pksorensen/vibecast/internal/session"
	"github.com/pksorensen/vibecast/internal/telemetry"
	"github.com/pksorensen/vibecast/internal/types"
	"github.com/pksorensen/vibecast/internal/util"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// HandleHookCommand dispatches to the appropriate hook handler.
func HandleHookCommand(args []string) {
	if len(args) < 1 {
		fmt.Fprintf(os.Stderr, "usage: vibecast hook <prompt|session|tool|post-tool|subagent-start|subagent-stop|stop|permission-request|pre-compact|post-compact>\n")
		os.Exit(1)
	}

	// Reconstruct parent context from W3C traceparent injected by the stream into the tmux session.
	// This connects hook spans as children of the vibecast.stream.start span.
	parentCtx := telemetry.ContextFromTraceparent(os.Getenv("TRACEPARENT"))
	ctx, span := telemetry.Tracer().Start(parentCtx, "vibecast.hook",
		trace.WithAttributes(attribute.String("hook.type", args[0])))
	defer span.End()
	_ = ctx

	switch args[0] {
	case "prompt":
		handleHookPrompt()
	case "session":
		handleHookSession()
	case "tool":
		handleHookTool()
	case "guard":
		handleHookGuard()
	case "post-tool":
		handleHookPostTool()
	case "subagent-start":
		handleHookSubagentStart()
	case "subagent-stop":
		handleHookSubagentStop()
	case "task-created":
		handleHookTaskCreated()
	case "task-completed":
		handleHookTaskCompleted()
	case "stop":
		handleHookStop()
	case "permission-request":
		handleHookPermissionRequest()
	case "pre-compact":
		handleHookPreCompact()
	case "post-compact":
		handleHookPostCompact()
	default:
		fmt.Fprintf(os.Stderr, "usage: vibecast hook <prompt|session|tool|post-tool|subagent-start|subagent-stop|stop|permission-request|pre-compact|post-compact>\n")
		os.Exit(1)
	}
}

func hookReadStdinAndFindSession() (json.RawMessage, *types.SessionFile, string, string, string) {
	stdinData, err := io.ReadAll(os.Stdin)
	if err != nil {
		util.DebugLog("hookReadStdin: stdin read error: %v", err)
		os.Exit(0)
	}

	var base struct {
		CWD            string `json:"cwd"`
		TranscriptPath string `json:"transcript_path"`
		SessionID      string `json:"session_id"`
	}
	if err := json.Unmarshal(stdinData, &base); err != nil {
		util.DebugLog("hookReadStdin: json unmarshal error: %v", err)
		os.Exit(0)
	}

	cwd := base.CWD
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	sf := session.FindSessionByWorkspace(cwd)
	if sf == nil {
		util.DebugLog("hookReadStdin: no session found for cwd=%s", cwd)
		os.Exit(0)
	}

	util.DebugLog("hookReadStdin: found session sessionId=%s, claudeSessionId=%s", sf.SessionID, base.SessionID)
	return json.RawMessage(stdinData), sf, cwd, base.TranscriptPath, base.SessionID
}

// ── Transcript cursor infrastructure ────────────────────────────────────────

func transcriptCursorDir(streamID string) string {
	return filepath.Join(session.VibecastDir(), "transcripts", streamID)
}

// TranscriptCursorDir is exported for use in stream cleanup.
func TranscriptCursorDir(streamID string) string {
	return transcriptCursorDir(streamID)
}

// skipEarlierTranscript starts the cursor at the end of a resumed transcript. The file holds the
// whole conversation, and a new job has no cursor yet, so its earlier answers would be posted again.
func skipEarlierTranscript(streamID, transcriptPath string) {
	cursorPath := transcriptCursorPath(streamID, transcriptPath)
	if _, err := os.Stat(cursorPath); err == nil {
		return
	}
	info, err := os.Stat(transcriptPath)
	if err != nil {
		return
	}
	os.MkdirAll(filepath.Dir(cursorPath), 0755)
	os.WriteFile(cursorPath, []byte(fmt.Sprintf("%d", info.Size())), 0644)
}

func transcriptCursorPath(streamID, transcriptPath string) string {
	h := sha256.Sum256([]byte(transcriptPath))
	prefix := fmt.Sprintf("%x", h[:8])
	return filepath.Join(transcriptCursorDir(streamID), prefix+".offset")
}

// codexMessageText concatenates the text of a codex rollout message's content blocks.
// Codex uses "output_text" for assistant messages and "input_text" for user messages
// (plain "text" tolerated for forward-compat); other block kinds are ignored.
func codexMessageText(content interface{}) string {
	arr, ok := content.([]interface{})
	if !ok {
		return ""
	}
	var sb strings.Builder
	for _, block := range arr {
		b, ok := block.(map[string]interface{})
		if !ok {
			continue
		}
		switch b["type"] {
		case "output_text", "input_text", "text":
			if s, ok := b["text"].(string); ok {
				sb.WriteString(s)
			}
		}
	}
	return sb.String()
}

// normalizeCodexRolloutLine translates one codex session-rollout JSONL entry into
// vibecast's canonical (claude-shaped) transcript line — {type:"assistant", message:{
// content:[{type:"text",text}]}} — so the shared ingestion layer (postAssistantTextBlocks,
// extractAssistantText, extractUsageFromTranscript) consumes it unchanged. Returns ok=false
// for any line that carries no assistant text.
//
// Only the assistant message is translated in v1; the developer message (the appended
// system prompt), user echoes, reasoning, and function_call/output items are dropped here
// (tool events surface via the PreToolUse/PostToolUse hooks, not the transcript). This is
// the pragmatic seed of the adapter-spec TranscriptReader seam — it formalizes into a
// per-agent reader when pi lands. Codex's rollout line types (session_meta, event_msg,
// response_item, turn_context) are disjoint from claude's, so the caller routes by `type`
// without needing to know which agent produced the file.
func normalizeCodexRolloutLine(entry map[string]interface{}) (map[string]interface{}, bool) {
	if entry["type"] != "response_item" {
		return nil, false
	}
	payload, ok := entry["payload"].(map[string]interface{})
	if !ok {
		return nil, false
	}
	if payload["type"] != "message" || payload["role"] != "assistant" {
		return nil, false
	}
	text := codexMessageText(payload["content"])
	if strings.TrimSpace(text) == "" {
		return nil, false
	}
	return map[string]interface{}{
		"type": "assistant",
		"message": map[string]interface{}{
			"content": []interface{}{
				map[string]interface{}{"type": "text", "text": text},
			},
		},
	}, true
}

func readTranscriptIncrement(streamID, transcriptPath string) []map[string]interface{} {
	if transcriptPath == "" {
		return nil
	}

	cursorPath := transcriptCursorPath(streamID, transcriptPath)
	os.MkdirAll(filepath.Dir(cursorPath), 0755)

	var offset int64
	if data, err := os.ReadFile(cursorPath); err == nil {
		fmt.Sscanf(string(data), "%d", &offset)
	}

	f, err := os.Open(transcriptPath)
	if err != nil {
		return nil
	}
	defer f.Close()

	if offset > 0 {
		if _, err := f.Seek(offset, 0); err != nil {
			return nil
		}
	}

	var lines []map[string]interface{}
	// Not a bufio.Scanner: a tool result can make one line longer than any fixed limit, and the
	// scanner then stops at that line for the rest of the session.
	reader := bufio.NewReaderSize(f, 256*1024)

	newOffset := offset
	meaningfulTypes := map[string]bool{
		"user": true, "assistant": true, "tool_use": true,
		"tool_result": true, "thinking": true, "result": true,
	}

	for {
		lineBytes, readErr := reader.ReadBytes('\n')
		if readErr != nil && !json.Valid(lineBytes) {
			break // the end, or a line still being written: the next hook reads it
		}
		newOffset += int64(len(lineBytes))

		var entry map[string]interface{}
		if err := json.Unmarshal(lineBytes, &entry); err != nil {
			continue
		}

		if t, ok := entry["type"].(string); ok && meaningfulTypes[t] {
			lines = append(lines, entry) // claude-native transcript line
		} else if norm, ok := normalizeCodexRolloutLine(entry); ok {
			norm["uuid"] = fmt.Sprintf("row%d", newOffset) // codex rows have no id
			if at, ok := entry["timestamp"].(string); ok {
				norm["timestamp"] = at
			}
			lines = append(lines, norm) // codex rollout line → canonical claude shape
		}
	}

	os.WriteFile(cursorPath, []byte(fmt.Sprintf("%d", newOffset)), 0644)

	return lines
}

// usageSubset pulls the token-usage fields we forward from a transcript message.
func usageSubset(usage map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	for _, k := range []string{"input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
		if v, ok := usage[k].(float64); ok && v > 0 {
			out[k] = int(v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// postAssistantTextBlocks emits one `assistant_response` per assistant text block in
// the given transcript increment. Claude Code only fires a Stop hook (final text) on a
// clean exit, so without this the activity feed loses all mid-run narration ("Now let
// me post…"). Each transcript line lands in exactly one increment (the cursor advances
// on read), so emitting wherever an increment is consumed yields each block exactly once.
func postAssistantTextBlocks(sf *types.SessionFile, lines []map[string]interface{}) {
	for _, line := range lines {
		if sc, ok := line["isSidechain"].(bool); ok && sc {
			continue // subagent internal turns stay out of the main thread
		}
		if t, _ := line["type"].(string); t != "assistant" {
			continue
		}
		msg, ok := line["message"].(map[string]interface{})
		if !ok {
			continue
		}
		content, ok := msg["content"].([]interface{})
		if !ok {
			continue
		}
		var usage map[string]interface{}
		if u, ok := msg["usage"].(map[string]interface{}); ok {
			usage = usageSubset(u)
		}
		for _, block := range content {
			b, ok := block.(map[string]interface{})
			if !ok {
				continue
			}
			if b["type"] != "text" {
				continue
			}
			text, ok := b["text"].(string)
			if !ok || strings.TrimSpace(text) == "" {
				continue
			}
			p := map[string]interface{}{
				"sessionId": sf.SessionID,
				"type":      "metadata",
				"subtype":   "assistant_response",
				"text":      text,
				"timestamp": time.Now().Unix(),
			}
			if usage != nil {
				p["usage"] = usage
			}
			payload, _ := json.Marshal(p)
			HookPostMetadata(sf, payload)
		}
	}
}

// readIncrementWithText reads the next transcript increment AND streams any assistant
// text blocks it contains as `assistant_response` metadata. Callers use the returned
// lines exactly as before (usage extraction, transcript persistence).
func readIncrementWithText(sf *types.SessionFile, transcriptPath string) []map[string]interface{} {
	lines := readTranscriptIncrement(sf.SessionID, transcriptPath)
	if len(lines) > 0 {
		postAssistantTextBlocks(sf, lines)
	}
	return lines
}

func readFirstUserPrompt(transcriptPath string) string {
	if transcriptPath == "" {
		return ""
	}
	f, err := os.Open(transcriptPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 256*1024), 256*1024)
	for scanner.Scan() {
		var entry map[string]interface{}
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue
		}
		t, _ := entry["type"].(string)
		if t != "user" {
			continue
		}
		msg, ok := entry["message"].(map[string]interface{})
		if !ok {
			continue
		}
		content, ok := msg["content"].([]interface{})
		if !ok {
			continue
		}
		for _, block := range content {
			b, ok := block.(map[string]interface{})
			if !ok {
				continue
			}
			if b["type"] == "text" {
				if text, ok := b["text"].(string); ok && text != "" {
					return text
				}
			}
		}
	}
	return ""
}

func extractUsageFromTranscript(lines []map[string]interface{}) map[string]interface{} {
	var inputTokens, outputTokens, cacheRead, cacheCreation float64
	found := false

	for _, line := range lines {
		t, _ := line["type"].(string)
		if t != "assistant" {
			continue
		}
		msg, ok := line["message"].(map[string]interface{})
		if !ok {
			continue
		}
		usage, ok := msg["usage"].(map[string]interface{})
		if !ok {
			continue
		}
		found = true
		if v, ok := usage["input_tokens"].(float64); ok {
			inputTokens += v
		}
		if v, ok := usage["output_tokens"].(float64); ok {
			outputTokens += v
		}
		if v, ok := usage["cache_read_input_tokens"].(float64); ok {
			cacheRead += v
		}
		if v, ok := usage["cache_creation_input_tokens"].(float64); ok {
			cacheCreation += v
		}
	}

	if !found {
		return nil
	}
	return map[string]interface{}{
		"input_tokens":                int(inputTokens),
		"output_tokens":               int(outputTokens),
		"cache_read_input_tokens":     int(cacheRead),
		"cache_creation_input_tokens": int(cacheCreation),
	}
}

// setLivesAuth authenticates a hook's /api/lives/* call: the runner's AGENTICS_TOKEN
// when set (an embedded ALP server binds the call to the job by it), otherwise the
// saved login token as before.
func setLivesAuth(req *http.Request) {
	util.ApplyAgenticsToken(req)
}

// HookPostMetadata posts metadata to the server.
func HookPostMetadata(sf *types.SessionFile, payload []byte) {
	hookPostMetadataResponse(sf, payload)
}

// hookPostMetadataResponse posts a metadata event and returns the Server's response
// body on 200, or nil on any failure. Callers that only fire-and-forget use
// HookPostMetadata; the background-wait handshake needs to read the reply.
func hookPostMetadataResponse(sf *types.SessionFile, payload []byte) []byte {
	_, span := telemetry.Tracer().Start(context.Background(), "vibecast.hook.metadata_post",
		trace.WithAttributes(
			attribute.String("session.id", sf.SessionID),
			attribute.String("server.host", sf.ServerHost),
		))
	defer span.End()

	url := util.ServerURL(sf.ServerHost, "/api/lives/metadata")
	span.SetAttributes(attribute.String("http.url", url))
	util.DebugLog("hookPostMetadata: POST %s (payload %d bytes)", url, len(payload))
	req, err := http.NewRequest("POST", url, bytes.NewReader(payload))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "request creation failed")
		util.DebugLog("hookPostMetadata: request creation error: %v", err)
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	setLivesAuth(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "request failed")
		util.DebugLog("hookPostMetadata: error: %v", err)
		return nil
	}
	defer resp.Body.Close()
	span.SetAttributes(attribute.Int("http.status_code", resp.StatusCode))
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		span.SetStatus(codes.Error, fmt.Sprintf("HTTP %d", resp.StatusCode))
		util.DebugLog("hookPostMetadata: non-200 status=%d body=%s", resp.StatusCode, string(body))
		return nil
	}
	util.DebugLog("hookPostMetadata: success (200)")
	noteTakesUpdates(sf.SessionID, body)
	return body
}

func handleHookPrompt() {
	stdinData, sf, _, transcriptPath, claudeSessionId := hookReadStdinAndFindSession()
	_ = claudeSessionId

	var hookInput struct {
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal(stdinData, &hookInput); err != nil {
		os.Exit(0)
	}

	p := map[string]interface{}{
		"sessionId": sf.SessionID,
		"type":      "metadata",
		"subtype":   "prompt",
		"prompt":    hookInput.Prompt,
		"timestamp": time.Now().Unix(),
	}

	if tl := readIncrementWithText(sf, transcriptPath); len(tl) > 0 {
		p["transcriptLines"] = tl
		if usage := extractUsageFromTranscript(tl); usage != nil {
			p["usage"] = usage
		}
	}

	payload := withUpdates(sf, p, "")
	HookPostMetadata(sf, payload)

	// A new prompt starts a fresh stop cycle; the previous cycle's blocks are spent.
	resetStopBlockCount(sf.SessionID)
	os.Exit(0)
}

func handleHookSession() {
	stdinData, sf, _, transcriptPath, claudeSessionId := hookReadStdinAndFindSession()
	util.DebugLog("[session] checkpoint A: entry, claudeSessionId=%s", claudeSessionId)

	// Discover-identity: for agents that generate their own session id (codex's UUIDv7),
	// the SessionStart hook is where we first learn it. Record it into the session file so it
	// surfaces the same way a pre-assigned (claude) id does. Fills empties only, so this is a
	// no-op for claude, whose id is already written at pane creation.
	if claudeSessionId != "" {
		if changed, err := session.RecordDiscoveredSessionID(sf.SessionID, claudeSessionId); err != nil {
			util.DebugLog("[session] RecordDiscoveredSessionID error: %v", err)
		} else if changed {
			util.DebugLog("[session] recorded discovered session id %s for stream %s", claudeSessionId, sf.SessionID)
		}
	}

	var hookInput struct {
		SessionID string `json:"session_id"`
		Source    string `json:"source"`
	}
	if err := json.Unmarshal(stdinData, &hookInput); err != nil {
		os.Exit(0)
	}

	p := map[string]interface{}{
		"sessionId":       sf.SessionID,
		"type":            "metadata",
		"subtype":         "session_start",
		"source":          hookInput.Source,
		"claudeSessionId": claudeSessionId,
		"timestamp":       time.Now().Unix(),
	}

	if summary := readFirstUserPrompt(transcriptPath); summary != "" {
		p["sessionSummary"] = summary
	}

	if hookInput.Source == "resume" {
		skipEarlierTranscript(sf.SessionID, transcriptPath)
	}
	if tl := readIncrementWithText(sf, transcriptPath); len(tl) > 0 {
		p["transcriptLines"] = tl
	}

	payload := withUpdates(sf, p, "")
	HookPostMetadata(sf, payload)

	broadcastID := sf.BroadcastID
	if broadcastID == "" {
		broadcastID = sf.SessionID
	}
	viewerURL := util.BuildViewerURL(sf.ServerHost, broadcastID)
	baseContext := fmt.Sprintf("This session is being broadcasted online at %s. Avoid showing sensitive secrets, API keys, or passwords in your output.", viewerURL)

	output, _ := json.Marshal(map[string]interface{}{
		"additionalContext": baseContext,
	})
	os.Stdout.Write(output)
	os.Exit(0)
}

// --- PreToolUse process-kill guard ----------------------------------------
//
// In a job-mode broadcast container, the agent, the vibecast broadcaster, tmux,
// and (when the container is reused) other sessions all share one PID namespace
// and run as the same user. A broad process kill therefore matches far more than
// the intended target:
//   - `pkill -f <pattern>` matches by FULL command line. The invoking shell's own
//     command line contains the pattern (self-kill), AND Claude's process matches
//     because vibecast launches it with the station system-prompt inline in argv
//     (so the project name / "Next.js" / "DronePoul" etc. live in Claude's argv).
//   - `killall <name>` / `pkill <name>` match by process name (node, claude, …).
//   - `kill -1` / `kill -- -<pgid>` signal whole process groups / everything.
// Any of these can terminate Claude's own pane mid-run and drop the session back
// to the lobby. We block them and tell the agent to target a specific PID.

var (
	reGuardSegSplit = regexp.MustCompile("&&|\\|\\||[;&|\n]")
	reGuardKillall  = regexp.MustCompile(`(^|\s)killall(\s|$)`)
	reGuardPkill    = regexp.MustCompile(`(^|\s)pkill(\s|$)`)
	reGuardPidfile  = regexp.MustCompile(`(^|\s)(-F|--pidfile)(\s|=|$)`)
	reGuardKill     = regexp.MustCompile(`(^|\s)kill(\s|$)`)
	reGuardGroupTgt = regexp.MustCompile(`(^|\s)-1(\s|$)|(^|\s)--\s+-\d+`)
)

// dangerousProcessKill reports whether a Bash command contains a broad,
// non-targeted process kill, and returns the offending form for agent feedback.
// Precise kills are allowed: `kill <pid>`, `pkill -F <pidfile>`, and read-only
// `pgrep` are never flagged.
func dangerousProcessKill(cmd string) (bool, string) {
	for _, seg := range reGuardSegSplit.Split(cmd, -1) {
		switch {
		case reGuardKillall.MatchString(seg):
			return true, "killall"
		case reGuardPkill.MatchString(seg) && !reGuardPidfile.MatchString(seg):
			return true, "pkill (by name or -f pattern)"
		case reGuardKill.MatchString(seg) && reGuardGroupTgt.MatchString(seg):
			return true, "kill on a process group / all processes (-1 / -- -<pgid>)"
		}
	}
	return false, ""
}

// guardDenialsDir/guardDenialsPath locate the per-stream deny ledger. A denied
// PreToolUse produces no PostToolUse and only stdout+exit-code on the wire, so the
// deny is otherwise invisible to the platform; C08 asserts on this ledger.
func guardDenialsDir() string {
	return filepath.Join(session.VibecastDir(), "guard-denials")
}

func guardDenialsPath(streamID string) string {
	return filepath.Join(guardDenialsDir(), streamID+".jsonl")
}

// recordGuardDeny appends one JSON line describing a blocked tool call to the
// stream's deny ledger. Best-effort observability: any error is swallowed so it can
// never weaken the block itself, and an empty streamID (no session for this cwd) is
// a no-op rather than a crash.
func recordGuardDeny(streamID, rule, tool, command, form, reason string) {
	if streamID == "" {
		return
	}
	if err := os.MkdirAll(guardDenialsDir(), 0755); err != nil {
		return
	}
	rec := map[string]interface{}{
		"streamId":  streamID,
		"timestamp": time.Now().Unix(),
		"rule":      rule,
		"tool":      tool,
		"command":   command,
		"form":      form,
		"reason":    reason,
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	f, err := os.OpenFile(guardDenialsPath(streamID), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(append(line, '\n'))
}

// handleHookGuard is a fast, synchronous PreToolUse guard. It does no network
// I/O, so it adds negligible latency to every Bash call. Registered as a
// separate sync hook so it can actually block (the broadcast `hook tool` runs
// async and cannot).
func handleHookGuard() {
	stdinData, _ := io.ReadAll(os.Stdin)
	var in struct {
		ToolName  string `json:"tool_name"`
		Cwd       string `json:"cwd"`
		ToolInput struct {
			Command string `json:"command"`
		} `json:"tool_input"`
	}
	if err := json.Unmarshal(stdinData, &in); err != nil {
		os.Exit(0)
	}
	// Match the shell tool case-insensitively: claude/codex name it "Bash", pi names it "bash".
	// The process-kill guard is about shell commands regardless of the agent's casing.
	if !strings.EqualFold(in.ToolName, "Bash") || in.ToolInput.Command == "" {
		os.Exit(0)
	}
	bad, form := dangerousProcessKill(in.ToolInput.Command)
	if !bad {
		os.Exit(0)
	}
	reason := fmt.Sprintf(
		"Blocked: `%s` is a broad process kill, disabled in this broadcast container.\n\n"+
			"This container shares one PID namespace between your agent, the live broadcaster, and Claude itself. "+
			"`pkill -f` matches by full command line and `killall`/`pkill <name>` match by process name — both ALSO match THIS Claude process "+
			"(its command line embeds the project name and system prompt) and the broadcaster, so the kill terminates your own live session.\n\n"+
			"Target a specific PID instead:\n"+
			"  • Capture the PID at launch:  mycmd & echo $! > /tmp/mycmd.pid   then   kill \"$(cat /tmp/mycmd.pid)\"\n"+
			"  • Or kill by recorded pidfile:  pkill -F /tmp/mycmd.pid\n"+
			"  • For `aspire run` / dev servers: kill the single PID you started, or use the tool's own stop command.\n\n"+
			"Do NOT use `pkill -f <pattern>`, `pkill <name>`, `killall`, or `kill -1`.",
		form,
	)
	// Best-effort deny ledger for observability (C08). Never gate the block on this.
	if sf := session.FindSessionByWorkspace(in.Cwd); sf != nil {
		recordGuardDeny(sf.SessionID, "process-kill", in.ToolName, in.ToolInput.Command, form, reason)
	}
	output, _ := json.Marshal(map[string]interface{}{
		// Legacy schema (matches the in-tree write guard) plus the current
		// PreToolUse schema, for compatibility across Claude Code versions.
		"decision": "block",
		"reason":   reason,
		"hookSpecificOutput": map[string]interface{}{
			"hookEventName":            "PreToolUse",
			"permissionDecision":       "deny",
			"permissionDecisionReason": reason,
		},
	})
	os.Stdout.Write(output)
	fmt.Fprintln(os.Stderr, reason)
	os.Exit(2)
}

func handleHookTool() {
	stdinData, sf, _, transcriptPath, claudeSessionId := hookReadStdinAndFindSession()
	util.DebugLog("[tool] checkpoint A: entry, tool stdin=%d bytes", len(stdinData))

	var hookInput struct {
		ToolName  string          `json:"tool_name"`
		ToolInput json.RawMessage `json:"tool_input"`
		ToolUseID string          `json:"tool_use_id"`
		AgentID   string          `json:"agent_id"` // the subagent that uses the tool
	}
	if err := json.Unmarshal(stdinData, &hookInput); err != nil {
		os.Exit(0)
	}

	util.DebugLog("[tool] checkpoint B: parsed tool_name=%s tool_use_id=%s", hookInput.ToolName, hookInput.ToolUseID)

	// Job mode: block writes/edits outside the allowed job work tree.
	// VIBECAST_ALLOWED_DIRECTORIES is set by the runner to the job work tree path.
	if os.Getenv("AGENTICS_JOB_MODE") == "1" {
		if allowedDir := os.Getenv("VIBECAST_ALLOWED_DIRECTORIES"); allowedDir != "" {
			// Extract file path from Write, Edit, MultiEdit, NotebookEdit tool inputs
			var filePath string
			switch hookInput.ToolName {
			case "Write", "Edit", "MultiEdit":
				var inp struct {
					FilePath string `json:"file_path"`
				}
				json.Unmarshal(hookInput.ToolInput, &inp)
				filePath = inp.FilePath
			case "NotebookEdit":
				var inp struct {
					NotebookPath string `json:"notebook_path"`
				}
				json.Unmarshal(hookInput.ToolInput, &inp)
				filePath = inp.NotebookPath
			}
			if filePath != "" {
				abs, err := filepath.Abs(filePath)
				if err == nil {
					allowed := filepath.Clean(allowedDir)
					// Block if the resolved path is not inside the job work tree
					if abs != allowed && !strings.HasPrefix(abs, allowed+string(filepath.Separator)) {
						reason := fmt.Sprintf(
							"Access denied: %s is outside the job work tree.\n\nThis job is restricted to: %s\n\nAll file modifications must be made within the job work tree.",
							abs, allowed,
						)
						output, _ := json.Marshal(map[string]interface{}{
							"decision": "block",
							"reason":   reason,
						})
						os.Stdout.Write(output)
						os.Exit(1)
					}
				}
			}
		}
	}

	if hookInput.ToolName == "ExitPlanMode" {
		var planInput struct {
			Plan string `json:"plan"`
		}
		if len(hookInput.ToolInput) > 0 {
			json.Unmarshal(hookInput.ToolInput, &planInput)
		}
		if planInput.Plan != "" {
			planPayload, _ := json.Marshal(map[string]interface{}{
				"sessionId":    sf.SessionID,
				"type":         "metadata",
				"subtype":      "plan",
				"planMarkdown": planInput.Plan,
				"timestamp":    time.Now().Unix(),
			})
			HookPostMetadata(sf, planPayload)
		}
	}

	var toolInput interface{}
	if len(hookInput.ToolInput) > 0 {
		json.Unmarshal(hookInput.ToolInput, &toolInput)
	}

	p := map[string]interface{}{
		"sessionId":       sf.SessionID,
		"type":            "metadata",
		"subtype":         "tool_use",
		"toolName":        hookInput.ToolName,
		"toolInput":       toolInput,
		"toolUseId":       hookInput.ToolUseID,
		"claudeSessionId": claudeSessionId,
		"transcriptPath":  transcriptPath,
		"timestamp":       time.Now().Unix(),
	}

	if tl := readIncrementWithText(sf, transcriptPath); len(tl) > 0 {
		p["transcriptLines"] = tl
	}

	payload := withUpdates(sf, p, hookInput.AgentID)
	HookPostMetadata(sf, payload)
	os.Exit(0)
}

func handleHookPostTool() {
	util.DebugLog("[post-tool] checkpoint A: entry")
	stdinData, sf, _, transcriptPath, claudeSessionId := hookReadStdinAndFindSession()
	util.DebugLog("[post-tool] checkpoint B: stdin read, %d bytes, sessionId=%s", len(stdinData), sf.SessionID)

	var hookInput struct {
		ToolName     string          `json:"tool_name"`
		ToolInput    json.RawMessage `json:"tool_input"`
		ToolResponse json.RawMessage `json:"tool_response"`
		ToolUseID    string          `json:"tool_use_id"`
		AgentID      string          `json:"agent_id"` // the subagent that used the tool
	}
	if err := json.Unmarshal(stdinData, &hookInput); err != nil {
		util.DebugLog("[post-tool] json unmarshal error: %v", err)
		os.Exit(0)
	}
	util.DebugLog("[post-tool] checkpoint C: parsed tool_name=%s tool_use_id=%s", hookInput.ToolName, hookInput.ToolUseID)

	var toolResponse interface{}
	if len(hookInput.ToolResponse) > 0 {
		var structured interface{}
		if err := json.Unmarshal(hookInput.ToolResponse, &structured); err == nil {
			toolResponse = structured
		} else {
			toolResponse = string(hookInput.ToolResponse)
		}
		if s, ok := toolResponse.(string); ok && len(s) > 2000 {
			toolResponse = s[:2000]
		}
	}

	var toolInput interface{}
	if len(hookInput.ToolInput) > 0 {
		json.Unmarshal(hookInput.ToolInput, &toolInput)
	}

	transcriptLines := readIncrementWithText(sf, transcriptPath)
	usage := extractUsageFromTranscript(transcriptLines)

	p := map[string]interface{}{
		"sessionId":       sf.SessionID,
		"type":            "metadata",
		"subtype":         "tool_use_end",
		"toolName":        hookInput.ToolName,
		"toolInput":       toolInput,
		"toolResponse":    toolResponse,
		"toolUseId":       hookInput.ToolUseID,
		"claudeSessionId": claudeSessionId,
		"transcriptPath":  transcriptPath,
		"timestamp":       time.Now().Unix(),
	}

	if usage != nil {
		p["usage"] = usage
	}

	if len(transcriptLines) > 0 {
		p["transcriptLines"] = transcriptLines
	}

	payload := withUpdates(sf, p, hookInput.AgentID)
	util.DebugLog("[post-tool] checkpoint D: posting metadata for tool_use_end %s", hookInput.ToolUseID)
	HookPostMetadata(sf, payload)
	util.DebugLog("[post-tool] checkpoint E: done")
	os.Exit(0)
}

func handleHookSubagentStart() {
	stdinData, sf, _, transcriptPath, claudeSessionId := hookReadStdinAndFindSession()
	_ = claudeSessionId

	var hookInput struct {
		AgentID   string `json:"agent_id"`
		AgentType string `json:"agent_type"`
		ToolInput struct {
			Prompt       string `json:"prompt"`
			Description  string `json:"description"`
			SubagentType string `json:"subagent_type"`
		} `json:"tool_input"`
	}
	if err := json.Unmarshal(stdinData, &hookInput); err != nil {
		os.Exit(0)
	}

	// Resolve subagent prompt suffix (env var or file)
	suffix := os.Getenv("SUBAGENT_PROMPT_SUFFIX")
	if suffix == "" {
		if f := os.Getenv("SUBAGENT_PROMPT_SUFFIX_FILE"); f != "" {
			if b, err := os.ReadFile(f); err == nil {
				suffix = strings.TrimSpace(string(b))
			}
		}
	}

	p := map[string]interface{}{
		"sessionId":      sf.SessionID,
		"type":           "metadata",
		"subtype":        "subagent_start",
		"agentId":        hookInput.AgentID,
		"agentType":      hookInput.AgentType,
		"prompt":         hookInput.ToolInput.Prompt,
		"description":    hookInput.ToolInput.Description,
		"subagentType":   hookInput.ToolInput.SubagentType,
		"promptSuffix":   suffix,
		"transcriptPath": transcriptPath,
		"timestamp":      time.Now().Unix(),
	}

	if tl := readIncrementWithText(sf, transcriptPath); len(tl) > 0 {
		p["transcriptLines"] = tl
	}

	payload := withUpdates(sf, p, "")
	HookPostMetadata(sf, payload)

	// Inject additionalContext into the subagent if a suffix is configured
	if suffix != "" {
		out, _ := json.Marshal(map[string]interface{}{
			"additionalContext": suffix,
		})
		os.Stdout.Write(out)
	}

	os.Exit(0)
}

func handleHookSubagentStop() {
	stdinData, sf, _, transcriptPath, claudeSessionId := hookReadStdinAndFindSession()
	_ = claudeSessionId

	var hookInput struct {
		AgentID             string `json:"agent_id"`
		AgentType           string `json:"agent_type"`
		AgentTranscriptPath string `json:"agent_transcript_path"`
	}
	if err := json.Unmarshal(stdinData, &hookInput); err != nil {
		os.Exit(0)
	}

	transcriptLines := readIncrementWithText(sf, transcriptPath)
	agentTranscriptLines := readTranscriptIncrement(sf.SessionID, hookInput.AgentTranscriptPath)
	agentPrompt := readFirstUserPrompt(hookInput.AgentTranscriptPath)

	p := map[string]interface{}{
		"sessionId":           sf.SessionID,
		"type":                "metadata",
		"subtype":             "subagent_stop",
		"agentId":             hookInput.AgentID,
		"agentType":           hookInput.AgentType,
		"transcriptPath":      transcriptPath,
		"agentTranscriptPath": hookInput.AgentTranscriptPath,
		"prompt":              agentPrompt,
		"timestamp":           time.Now().Unix(),
	}

	if len(transcriptLines) > 0 {
		p["transcriptLines"] = transcriptLines
	}
	if len(agentTranscriptLines) > 0 {
		p["agentTranscriptLines"] = agentTranscriptLines
		toolUseIDs := extractToolUseIDs(agentTranscriptLines)
		if len(toolUseIDs) > 0 {
			p["toolUseIds"] = toolUseIDs
		}
	}

	payload := withUpdates(sf, p, "")
	HookPostMetadata(sf, payload)
	os.Exit(0)
}

func handleHookTaskCreated() {
	stdinData, sf, _, _, _ := hookReadStdinAndFindSession()

	var hookInput struct {
		TaskID          string `json:"task_id"`
		TaskSubject     string `json:"task_subject"`
		TaskDescription string `json:"task_description"`
		TeammateName    string `json:"teammate_name"`
		TeamName        string `json:"team_name"`
	}
	if err := json.Unmarshal(stdinData, &hookInput); err != nil {
		os.Exit(0)
	}

	p := map[string]interface{}{
		"sessionId":       sf.SessionID,
		"type":            "metadata",
		"subtype":         "task_created",
		"taskId":          hookInput.TaskID,
		"taskSubject":     hookInput.TaskSubject,
		"taskDescription": hookInput.TaskDescription,
		"teammateName":    hookInput.TeammateName,
		"teamName":        hookInput.TeamName,
		"timestamp":       time.Now().Unix(),
	}

	payload, _ := json.Marshal(p)
	HookPostMetadata(sf, payload)
	os.Exit(0)
}

func handleHookTaskCompleted() {
	stdinData, sf, _, _, _ := hookReadStdinAndFindSession()

	var hookInput struct {
		TaskID       string `json:"task_id"`
		TaskSubject  string `json:"task_subject"`
		TeammateName string `json:"teammate_name"`
		TeamName     string `json:"team_name"`
	}
	if err := json.Unmarshal(stdinData, &hookInput); err != nil {
		os.Exit(0)
	}

	p := map[string]interface{}{
		"sessionId":    sf.SessionID,
		"type":         "metadata",
		"subtype":      "task_completed",
		"taskId":       hookInput.TaskID,
		"taskSubject":  hookInput.TaskSubject,
		"teammateName": hookInput.TeammateName,
		"teamName":     hookInput.TeamName,
		"timestamp":    time.Now().Unix(),
	}

	payload, _ := json.Marshal(p)
	HookPostMetadata(sf, payload)
	os.Exit(0)
}

// waitForFinalAssistant reads the transcript increment for a completed turn and
// returns the accumulated lines plus the extracted final assistant text and usage.
//
// Claude Code fires the Stop hook BEFORE it has flushed the turn's final assistant
// message to the transcript file (observed on fast, no-tool turns: at Stop time the
// transcript holds only the user prompt; the assistant line lands milliseconds
// later). A single read at Stop therefore loses the final response from the activity
// feed. This keeps consuming increments — the cursor advances each read, so the
// late-flushed assistant line is picked up exactly once — until the final message
// appears, or the deadline elapses. The final message is what the Stop hook was told
// it is. An increment may hold an earlier text, or a tool call with its usage, so
// "some text" is not enough; it is only the rule when final is empty. Turns that
// legitimately end with no assistant text pay the full (bounded) wait; that is rare.
func waitForFinalAssistant(streamID, transcriptPath, final string, timeout time.Duration) (lines []map[string]interface{}, text string, usage map[string]interface{}) {
	squeeze := func(s string) string { return strings.Join(strings.Fields(s), "") }
	final = squeeze(final)
	lines = readTranscriptIncrement(streamID, transcriptPath)
	deadline := time.Now().Add(timeout)
	for {
		text = extractAssistantText(lines)
		usage = extractUsageFromTranscript(lines)
		if final == "" && (text != "" || usage != nil) || final != "" && strings.Contains(squeeze(text), final) {
			return
		}
		if !time.Now().Before(deadline) {
			return
		}
		time.Sleep(50 * time.Millisecond)
		if more := readTranscriptIncrement(streamID, transcriptPath); len(more) > 0 {
			lines = append(lines, more...)
		}
	}
}

// backgroundTask mirrors one entry of the Stop hook payload's background_tasks
// array: the shells, subagents, monitors and workflows Claude Code has in flight
// at the moment the turn ends. The command field is deliberately not modelled —
// it can carry secrets and never leaves the hook.
type backgroundTask struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Status      string `json:"status"`
	Description string `json:"description"`
}

// backgroundTaskFinished reports whether a task has reached a terminal state and
// therefore will not wake the session. Unknown statuses count as in flight: a park
// that turns out to be unnecessary costs one idle hold, while a missed park costs
// the job.
func backgroundTaskFinished(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "complete", "failed", "error", "cancelled", "canceled", "killed":
		return true
	}
	return false
}

// parseStopBackgroundWork extracts the work that will re-invoke this session after
// the turn ends. The third return distinguishes "the payload says there is nothing
// left" from "the payload does not carry this information at all" — codex, pi and
// pre-2.1 Claude Code send no background_tasks key, and those agents must keep the
// legacy pane-scrape path rather than be treated as finished.
func parseStopBackgroundWork(stdinData []byte) (tasks []backgroundTask, crons []map[string]interface{}, present bool) {
	var in struct {
		BackgroundTasks *[]backgroundTask         `json:"background_tasks"`
		SessionCrons    *[]map[string]interface{} `json:"session_crons"`
	}
	if json.Unmarshal(stdinData, &in) != nil {
		return nil, nil, false
	}
	if in.BackgroundTasks == nil && in.SessionCrons == nil {
		return nil, nil, false
	}
	if in.BackgroundTasks != nil {
		for _, t := range *in.BackgroundTasks {
			if !backgroundTaskFinished(t.Status) {
				tasks = append(tasks, t)
			}
		}
	}
	if in.SessionCrons != nil {
		crons = *in.SessionCrons
	}
	return tasks, crons, true
}

// backgroundWaitHoldMinutes is how long the server keeps the session marked active
// while it is parked. It is a bound, not a promise: the runner's own max timeout
// remains the backstop, and any real activity after the wake clears the hold.
func backgroundWaitHoldMinutes() int {
	const def = 30
	raw := strings.TrimSpace(os.Getenv("AGENTICS_BACKGROUND_WAIT_HOLD_MINUTES"))
	if raw == "" {
		return def
	}
	var n int
	if _, err := fmt.Sscanf(raw, "%d", &n); err != nil || n <= 0 {
		return def
	}
	return n
}

// postBackgroundWait tells the server the session parked rather than finished, so
// the activity endpoint keeps reporting it active and the runner does not conclude
// the job at idle timeout.
func postBackgroundWait(sf *types.SessionFile, tasks []backgroundTask, crons []map[string]interface{}) bool {
	items := make([]map[string]interface{}, 0, len(tasks)+len(crons))
	for _, t := range tasks {
		items = append(items, map[string]interface{}{
			"id":          t.ID,
			"kind":        t.Type,
			"status":      t.Status,
			"description": t.Description,
		})
	}
	for _, c := range crons {
		item := map[string]interface{}{"kind": "cron"}
		for _, key := range []string{"id", "description", "prompt", "name"} {
			if v, ok := c[key].(string); ok && v != "" {
				if key == "id" {
					item["id"] = v
				} else if _, taken := item["description"]; !taken {
					item["description"] = v
				}
			}
		}
		items = append(items, item)
	}

	p := map[string]interface{}{
		"sessionId":   sf.SessionID,
		"type":        "metadata",
		"subtype":     "background_wait",
		"waitingOn":   items,
		"holdMinutes": backgroundWaitHoldMinutes(),
		"timestamp":   time.Now().Unix(),
	}
	payload, _ := json.Marshal(p)

	var ack struct {
		BackgroundHoldUntil int64 `json:"backgroundHoldUntil"`
	}
	body := hookPostMetadataResponse(sf, payload)
	if body == nil || json.Unmarshal(body, &ack) != nil || ack.BackgroundHoldUntil <= 0 {
		return false
	}
	return true
}

// endWithTurn ends the job with the agent's answer as its message. Commits stay in the
// workspace, which the next turn gets back; only their names are reported.
func endWithTurn(cwd, answer string) {
	payload, _ := json.Marshal(turnEndPayload(cwd, answer))
	// A second stop while the first is in flight is a no-op in the control server.
	if _, err := control.ControlHTTPRequestWithBody(control.ControlSocketPath(), "POST", "/stop-broadcast", payload); err != nil {
		util.DebugLog("[turn-end] stop request failed: %v — the runner will end the job when it has been idle", err)
	}
}

// finalAnswer is the agent's closing message. The transcript text also holds what it said
// between its tool calls, which the terminal already shows.
func finalAnswer(stopPayload []byte, transcriptText string) string {
	var in struct {
		LastAssistantMessage string `json:"last_assistant_message"`
	}
	if json.Unmarshal(stopPayload, &in) == nil && strings.TrimSpace(in.LastAssistantMessage) != "" {
		return in.LastAssistantMessage
	}
	return transcriptText
}

func turnEndPayload(cwd, answer string) map[string]string {
	p := map[string]string{"conclusion": "success", "message": answer}
	if out, err := exec.Command("git", "-C", cwd, "log", "-1", "--format=%H").Output(); err == nil {
		p["gitCommit"] = strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("git", "-C", cwd, "rev-parse", "--abbrev-ref", "HEAD").Output(); err == nil {
		p["gitBranch"] = strings.TrimSpace(string(out))
	}
	return p
}

func handleHookStop() {
	stdinData, sf, cwd, transcriptPath, _ := hookReadStdinAndFindSession()

	transcriptLines, text, usage := waitForFinalAssistant(sf.SessionID, transcriptPath, finalAnswer(stdinData, ""), 2*time.Second)

	// Fallback for agents without a Claude-format transcript to parse (pi, whose session JSONL is
	// its own format): the Stop hook payload carries last_assistant_message + transcript_lines
	// directly. Claude/codex still prefer the transcript-derived values above; these only fill in
	// when the transcript yielded nothing.
	if text == "" || len(transcriptLines) == 0 {
		var in struct {
			LastAssistantMessage string                   `json:"last_assistant_message"`
			TranscriptLines      []map[string]interface{} `json:"transcript_lines"`
		}
		if json.Unmarshal(stdinData, &in) == nil {
			if text == "" && in.LastAssistantMessage != "" {
				text = in.LastAssistantMessage
			}
			if len(transcriptLines) == 0 && len(in.TranscriptLines) > 0 {
				transcriptLines = in.TranscriptLines
			}
		}
	}

	if text != "" || usage != nil {
		p := map[string]interface{}{
			"sessionId": sf.SessionID,
			"type":      "metadata",
			"subtype":   "assistant_response",
			"timestamp": time.Now().Unix(),
		}
		if text != "" {
			p["text"] = text
		}
		if usage != nil {
			p["usage"] = usage
		}
		if len(transcriptLines) > 0 {
			p["transcriptLines"] = transcriptLines
		}
		payload := withUpdates(sf, p, "")
		HookPostMetadata(sf, payload)
	}

	// Park instead of forcing continuation. Modern Claude Code ends a turn while
	// background shells, subagents, monitors, workflows or a scheduled wake-up are
	// still in flight, and re-invokes itself when that work completes (verified: the
	// wake fires, and the Stop payload of the woken turn carries an empty
	// background_tasks). Blocking here would spend a full round-trip per poll on
	// something the agent is already going to be woken for. So allow the stop, tell
	// the server the session is parked rather than finished, and leave every gate
	// below — auto-git included, since mid-work changes are not ready to commit —
	// for the true final stop.
	waitingTasks, waitingCrons, bgPresent := parseStopBackgroundWork(stdinData)
	if bgPresent && (len(waitingTasks) > 0 || len(waitingCrons) > 0) {
		util.DebugLog("[stop] background work in flight: %d task(s), %d cron(s)", len(waitingTasks), len(waitingCrons))
		// Park only if the Server confirms it is holding the session active. A Server
		// that predates this feature accepts the event and does nothing, and parking
		// against it would hand the Runner a silent session to conclude at idle
		// timeout — strictly worse than the forced continuation it replaces. No
		// confirmation therefore means fall through to the pre-existing behavior.
		if postBackgroundWait(sf, waitingTasks, waitingCrons) {
			// A park is not a refusal to call stop_broadcast, so it must not spend the
			// block budget that would otherwise auto-conclude the job as incomplete.
			resetStopBlockCount(sf.SessionID)
			os.Exit(0)
		}
		util.DebugLog("[stop] server did not confirm a hold — falling through to stop enforcement")
	}

	// Auto-git: block stop if uncommitted changes exist — a bounded number of
	// consecutive times. A tree the agent cannot clean (a file it may not commit)
	// would otherwise block every stop until the job times out; past the budget the
	// stop proceeds and stop_broadcast's own uncommitted-changes refusal still holds.
	if os.Getenv("AGENTICS_AUTO_GIT") == "1" {
		out, err := exec.Command("git", "-C", cwd, "status", "--porcelain").Output()
		dirty := err == nil && len(strings.TrimSpace(string(out))) > 0
		if !dirty {
			resetAutoGitBlockCount(sf.SessionID)
		} else if n := readAutoGitBlockCount(sf.SessionID); n >= maxAutoGitStopBlocks {
			util.DebugLog("[auto-git] %d consecutive dirty-tree blocks — letting stop proceed", n)
		} else {
			writeAutoGitBlockCount(sf.SessionID, n+1)
			hint := os.Getenv("AGENTICS_COMMIT_MESSAGE_HINT")
			if hint == "" {
				hint = "Use semantic commits: feat(scope): description"
			}
			reason := fmt.Sprintf(
				"You have uncommitted changes — commit them before finishing the session.\n\nCommit message guidance: %s\n\nUncommitted files:\n%s",
				hint, strings.TrimSpace(string(out)),
			)
			output, _ := json.Marshal(map[string]interface{}{
				"decision": "block",
				"reason":   reason,
			})
			os.Stdout.Write(output)
			// Exit 2 is the blocking code in both Claude Code and codex (reason on
			// stderr); exit 1 is a non-blocking hook error — codex then shows
			// "Stop hook (failed)" and the agent goes idle with the work uncommitted.
			fmt.Fprint(os.Stderr, reason)
			os.Exit(2)
		}
	}

	// One turn is the whole job: the answer is the result, and the next message starts a new
	// job that resumes this conversation. The agent is never told about stop_broadcast here.
	if util.EndsWithTurn() {
		endWithTurn(cwd, finalAnswer(stdinData, text))
		os.Exit(0)
	}

	// Job mode: enforce that stop_broadcast was called before allowing Claude to exit.
	// Only active when AGENTICS_JOB_MODE=1 (set by pks-cli job runner).
	// Regular interactive users (npx vibecast) are unaffected.
	if os.Getenv("AGENTICS_JOB_MODE") == "1" {
		// Legacy fallback for agents whose Stop payload carries no background_tasks
		// at all (codex, pi, pre-2.1 Claude Code): scrape the pane for the status-line
		// agent counter. When the payload does report background work, the park above
		// has already handled it and this pane scrape must not run — it would block a
		// stop the payload just told us is genuine.
		//
		// Sleep 60s before blocking — the tmux pane won't update while the hook is
		// blocking Claude, so we give agents time to finish between hook invocations.
		if tmuxPane := os.Getenv("TMUX_PANE"); !bgPresent && tmuxPane != "" {
			if out, err := exec.Command("tmux", "capture-pane", "-p", "-t", tmuxPane).Output(); err == nil {
				if matched, _ := regexp.MatchString(`\d+ local agents`, string(out)); matched {
					time.Sleep(60 * time.Second)
					reason := "Background agents are still running. Waiting for them to complete."
					output, _ := json.Marshal(map[string]interface{}{
						"decision": "block",
						"reason":   reason,
					})
					os.Stdout.Write(output)
					os.Exit(2)
				}
			}
		}

		sockPath := control.ControlSocketPath()
		statusBody, err := control.ControlHTTPRequest(sockPath, "GET", "/status")
		if err != nil {
			util.DebugLog("[stop-enforce] status probe failed sock=%s err=%v — letting exit proceed", sockPath, err)
		}
		if err == nil {
			var statusResp struct {
				Phase string `json:"phase"`
			}
			if json.Unmarshal([]byte(statusBody), &statusResp) == nil && statusResp.Phase == "live" {
				// stop_broadcast has not been called yet
				count := readStopBlockCount(sf.SessionID)
				util.DebugLog("[stop-enforce] phase=live, stop_broadcast not called, blockCount=%d", count)
				if count < 2 {
					writeStopBlockCount(sf.SessionID, count+1)
					reason := "Before finishing, you must call the stop_broadcast MCP tool to finalize the session.\n\n" +
						"This tool records what was accomplished and triggers proper session cleanup.\n\n" +
						"Tool: stop_broadcast\n" +
						"Parameters:\n" +
						"  - message (string): A concise summary of what was accomplished this session\n" +
						"  - conclusion (string): One of \"success\", \"failure\", or \"cancelled\"\n\n" +
						"Example: call stop_broadcast with message=\"Implemented feature X and wrote tests\" conclusion=\"success\"\n\n" +
						"Please call stop_broadcast now, then you may finish."
					output, _ := json.Marshal(map[string]interface{}{
						"decision": "block",
						"reason":   reason,
					})
					os.Stdout.Write(output)
					os.Exit(2)
				}
				// Fallback after 2 blocked attempts: auto-call stop_broadcast as "incomplete"
				util.DebugLog("[stop-enforce] blockCount>=2, auto-calling stop_broadcast conclusion=incomplete")
				stopPayload, _ := json.Marshal(map[string]string{
					"conclusion": "incomplete",
					"message":    "Session ended without explicit stop_broadcast call",
				})
				control.ControlHTTPRequestWithBody(sockPath, "POST", "/stop-broadcast", stopPayload)
			} else {
				util.DebugLog("[stop-enforce] phase!=live (or unparseable): body=%q — stop_broadcast already handled, exit clean", statusBody)
			}
		}
	}

	os.Exit(0)
}

func handleHookPermissionRequest() {
	stdinData, sf, _, _, _ := hookReadStdinAndFindSession()

	var hookInput struct {
		ToolName              string          `json:"tool_name"`
		ToolInput             json.RawMessage `json:"tool_input"`
		ToolUseID             string          `json:"tool_use_id"`
		PermissionSuggestions json.RawMessage `json:"permission_suggestions"`
	}
	if err := json.Unmarshal(stdinData, &hookInput); err != nil {
		os.Exit(0)
	}

	var toolInput interface{}
	if len(hookInput.ToolInput) > 0 {
		json.Unmarshal(hookInput.ToolInput, &toolInput)
	}

	// Build a short label for the vote question (e.g. "Write(.claude/agents/foo.md)")
	question := hookInput.ToolName
	if ti, ok := toolInput.(map[string]interface{}); ok {
		for _, k := range []string{"file_path", "path", "command"} {
			if v, ok := ti[k].(string); ok && v != "" {
				question = hookInput.ToolName + "(" + v + ")"
				break
			}
		}
	}

	util.DebugLog("[permission-request] toolName=%s toolUseId=%s sessionId=%s question=%s", hookInput.ToolName, hookInput.ToolUseID, sf.SessionID, question)

	// Answering AskUserQuestion / AskFollowupQuestion is the implicit approval — there is
	// nothing for the team to vote on. Skip posting to avoid cluttering the chat.
	if hookInput.ToolName == "AskUserQuestion" || hookInput.ToolName == "AskFollowupQuestion" {
		os.Exit(0)
	}

	// Post to metadata — creates the vote record on the server and broadcasts a vote card to chat.
	// Then block and poll GET /question-vote until team resolves the vote (or 30s timeout).
	// If team votes Deny: output {"decision":"deny"} + exit 1. Allow or timeout: exit 0.
	//
	// When Claude Code doesn't supply a tool_use_id (common for PreToolUse permission hooks),
	// we generate a synthetic one using the same perm-<streamId>-<ms> format the server uses
	// as a fallback. Sending it ourselves ensures the server uses OUR id — so we can poll for it.
	syntheticId := hookInput.ToolUseID == ""
	toolUseId := hookInput.ToolUseID
	if toolUseId == "" {
		toolUseId = fmt.Sprintf("perm-%s-%d", sf.SessionID, time.Now().UnixMilli())
	}

	// Root span for the entire permission lifecycle — visible in Aspire traces.
	hookStart := time.Now()
	_, span := telemetry.Tracer().Start(
		telemetry.ContextFromTraceparent(os.Getenv("TRACEPARENT")),
		"vibecast.permission_request",
		trace.WithAttributes(
			attribute.String("session.id", sf.SessionID),
			attribute.String("tool.name", hookInput.ToolName),
			attribute.String("tool.use_id", toolUseId),
			attribute.String("question", question),
			attribute.Bool("synthetic_id", syntheticId),
		),
	)
	defer span.End()

	p := map[string]interface{}{
		"sessionId": sf.SessionID,
		"type":      "metadata",
		"subtype":   "permission_request",
		"toolName":  hookInput.ToolName,
		"toolInput": toolInput,
		"toolUseId": toolUseId,
		"question":  question,
		"timestamp": time.Now().Unix(),
	}
	if len(hookInput.PermissionSuggestions) > 0 {
		var ps interface{}
		json.Unmarshal(hookInput.PermissionSuggestions, &ps)
		p["permissionSuggestions"] = ps
	}
	payload, _ := json.Marshal(p)
	HookPostMetadata(sf, payload)
	span.AddEvent("metadata_posted", trace.WithAttributes(attribute.String("tool.use_id", toolUseId)))
	util.DebugLog("[permission-request] metadata posted toolUseId=%s syntheticId=%v", toolUseId, syntheticId)

	// Poll for the resolved vote (2s interval, 31s total — slightly longer than the 30s voteDeadline
	// so the server's auto-resolve fires first and the hook sees a resolved answer before timing out).
	voteURL := util.ServerURL(sf.ServerHost, fmt.Sprintf("/api/lives/question-vote?sessionId=%s&toolUseId=%s",
		sf.SessionID, toolUseId))
	util.DebugLog("[permission-request] polling voteURL=%s", voteURL)

	deadline := time.Now().Add(31 * time.Second)
	attempt := 0
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		attempt++
		elapsedMs := time.Since(hookStart).Milliseconds()

		_, pollSpan := telemetry.Tracer().Start(context.Background(), "vibecast.permission_request.poll",
			trace.WithAttributes(
				attribute.String("session.id", sf.SessionID),
				attribute.String("tool.use_id", toolUseId),
				attribute.Int("poll.attempt", attempt),
				attribute.Int64("poll.elapsed_ms", elapsedMs),
			),
		)

		req, err := http.NewRequest("GET", voteURL, nil)
		if err != nil {
			pollSpan.RecordError(err)
			pollSpan.SetAttributes(attribute.String("poll.error", err.Error()))
			pollSpan.End()
			util.DebugLog("[permission-request] poll #%d request error: %v", attempt, err)
			continue
		}
		setLivesAuth(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			pollSpan.RecordError(err)
			pollSpan.SetAttributes(attribute.String("poll.error", err.Error()))
			pollSpan.End()
			util.DebugLog("[permission-request] poll #%d http error: %v", attempt, err)
			continue
		}
		httpStatus := resp.StatusCode
		var vote struct {
			ResolvedAnswer *string `json:"resolvedAnswer"`
			VoteDeadline   int64   `json:"voteDeadline"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&vote)
		resp.Body.Close()

		pollSpan.SetAttributes(
			attribute.Int("poll.http_status", httpStatus),
			attribute.Bool("poll.resolved", vote.ResolvedAnswer != nil),
		)
		if vote.ResolvedAnswer != nil {
			pollSpan.SetAttributes(attribute.String("poll.answer", *vote.ResolvedAnswer))
		}
		if decodeErr != nil {
			pollSpan.RecordError(decodeErr)
			pollSpan.SetAttributes(attribute.String("poll.decode_error", decodeErr.Error()))
			pollSpan.End()
			util.DebugLog("[permission-request] poll #%d decode error (status=%d): %v", attempt, httpStatus, decodeErr)
			continue
		}
		pollSpan.End()
		util.DebugLog("[permission-request] poll #%d status=%d resolved=%v answer=%v elapsed=%dms",
			attempt, httpStatus, vote.ResolvedAnswer != nil,
			func() string {
				if vote.ResolvedAnswer != nil {
					return *vote.ResolvedAnswer
				}
				return "<nil>"
			}(),
			elapsedMs,
		)

		if vote.ResolvedAnswer != nil {
			decision := *vote.ResolvedAnswer
			span.SetAttributes(
				attribute.String("decision", decision),
				attribute.String("decision.source", "team_vote"),
				attribute.Int("poll.final_attempt", attempt),
				attribute.Int64("poll.total_elapsed_ms", time.Since(hookStart).Milliseconds()),
			)
			span.AddEvent("vote_resolved", trace.WithAttributes(attribute.String("answer", decision)))
			util.DebugLog("[permission-request] resolved toolUseId=%s answer=%s attempt=%d", toolUseId, decision, attempt)
			if strings.EqualFold(decision, "deny") {
				span.SetStatus(codes.Error, "permission denied by team")
				out, _ := json.Marshal(map[string]interface{}{
					"decision": "deny",
					"reason":   "Team voted to deny this operation.",
				})
				os.Stdout.Write(out)
				os.Exit(1)
			}
			// Allow (or any answer that isn't "deny")
			os.Exit(0)
		}
	}

	// Timeout — allow by default so Claude isn't stuck indefinitely.
	span.SetAttributes(
		attribute.String("decision", "allow"),
		attribute.String("decision.source", "timeout"),
		attribute.Int("poll.total_attempts", attempt),
		attribute.Int64("poll.total_elapsed_ms", time.Since(hookStart).Milliseconds()),
	)
	span.AddEvent("permission_timed_out")
	util.DebugLog("[permission-request] vote timed out after %d polls, allowing by default toolUseId=%s", attempt, toolUseId)
	os.Exit(0)
}

func handleHookPreCompact() {
	stdinData, sf, _, transcriptPath, _ := hookReadStdinAndFindSession()

	var hookInput struct {
		Trigger            string `json:"trigger"`             // "auto" | "manual"
		CustomInstructions string `json:"custom_instructions"` // user's compact instructions, if any
	}
	json.Unmarshal(stdinData, &hookInput)

	_, span := telemetry.Tracer().Start(context.Background(), "vibecast.compact",
		trace.WithAttributes(
			attribute.String("session.id", sf.SessionID),
			attribute.String("compact.trigger", hookInput.Trigger),
		))
	// Span ends in post-compact — we stash the span context so it can be resumed.
	// For simplicity we just end the start span here and emit a separate end span in post-compact.
	span.End()

	p := map[string]interface{}{
		"sessionId": sf.SessionID,
		"type":      "metadata",
		"subtype":   "pre_compact",
		"trigger":   hookInput.Trigger,
		"timestamp": time.Now().Unix(),
	}
	if hookInput.CustomInstructions != "" {
		p["customInstructions"] = hookInput.CustomInstructions
	}
	if tl := readIncrementWithText(sf, transcriptPath); len(tl) > 0 {
		p["transcriptLines"] = tl
	}

	payload := withUpdates(sf, p, "")
	HookPostMetadata(sf, payload)
	os.Exit(0)
}

func handleHookPostCompact() {
	stdinData, sf, _, transcriptPath, _ := hookReadStdinAndFindSession()

	var hookInput struct {
		Summary string `json:"summary"` // the compact summary text Claude produced
	}
	json.Unmarshal(stdinData, &hookInput)

	_, span := telemetry.Tracer().Start(context.Background(), "vibecast.compact.end",
		trace.WithAttributes(
			attribute.String("session.id", sf.SessionID),
			attribute.Bool("has_summary", hookInput.Summary != ""),
		))
	span.End()

	p := map[string]interface{}{
		"sessionId": sf.SessionID,
		"type":      "metadata",
		"subtype":   "post_compact",
		"timestamp": time.Now().Unix(),
	}
	if hookInput.Summary != "" {
		// Truncate to avoid huge payloads — first 500 chars is plenty for the activity log.
		summary := hookInput.Summary
		if len(summary) > 500 {
			summary = summary[:500] + "…"
		}
		p["summary"] = summary
	}
	if tl := readIncrementWithText(sf, transcriptPath); len(tl) > 0 {
		p["transcriptLines"] = tl
	}

	payload := withUpdates(sf, p, "")
	HookPostMetadata(sf, payload)
	os.Exit(0)
}

// maxAutoGitStopBlocks bounds consecutive Stop-hook blocks for an uncommitted tree.
const maxAutoGitStopBlocks = 3

func autoGitBlockPath(streamID string) string {
	return filepath.Join(transcriptCursorDir(streamID), "autogit_stop_blocks")
}

func readAutoGitBlockCount(streamID string) int {
	data, err := os.ReadFile(autoGitBlockPath(streamID))
	if err != nil {
		return 0
	}
	var n int
	fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &n)
	return n
}

func writeAutoGitBlockCount(streamID string, n int) {
	os.MkdirAll(transcriptCursorDir(streamID), 0755)
	os.WriteFile(autoGitBlockPath(streamID), []byte(fmt.Sprintf("%d", n)), 0644)
}

func resetAutoGitBlockCount(streamID string) {
	os.Remove(autoGitBlockPath(streamID))
}

func readStopBlockCount(streamID string) int {
	path := filepath.Join(transcriptCursorDir(streamID), "stop_blocks")
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var n int
	fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &n)
	return n
}

// resetStopBlockCount clears the consecutive-block counter. The counter exists to
// stop an endless "call stop_broadcast" loop, so it has to count consecutive
// blocks: without a reset it is a lifetime budget of two, and the third legitimate
// stop in a long session gets auto-concluded as incomplete mid-work.
func resetStopBlockCount(streamID string) {
	path := filepath.Join(transcriptCursorDir(streamID), "stop_blocks")
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		util.DebugLog("[stop-enforce] could not reset block count: %v", err)
	}
}

func writeStopBlockCount(streamID string, n int) {
	dir := transcriptCursorDir(streamID)
	os.MkdirAll(dir, 0755)
	path := filepath.Join(dir, "stop_blocks")
	os.WriteFile(path, []byte(fmt.Sprintf("%d", n)), 0644)
}

func extractToolUseIDs(lines []map[string]interface{}) []string {
	var ids []string
	for _, line := range lines {
		t, _ := line["type"].(string)
		if t != "assistant" {
			continue
		}
		msg, ok := line["message"].(map[string]interface{})
		if !ok {
			continue
		}
		content, ok := msg["content"].([]interface{})
		if !ok {
			continue
		}
		for _, block := range content {
			blockMap, ok := block.(map[string]interface{})
			if !ok {
				continue
			}
			blockType, _ := blockMap["type"].(string)
			if blockType == "tool_use" {
				if id, ok := blockMap["id"].(string); ok && id != "" {
					ids = append(ids, id)
				}
			}
		}
	}
	return ids
}

func extractAssistantText(lines []map[string]interface{}) string {
	var parts []string
	for _, line := range lines {
		t, _ := line["type"].(string)
		if t != "assistant" {
			continue
		}
		msg, ok := line["message"].(map[string]interface{})
		if !ok {
			continue
		}
		content, ok := msg["content"].([]interface{})
		if !ok {
			continue
		}
		for _, block := range content {
			blockMap, ok := block.(map[string]interface{})
			if !ok {
				continue
			}
			blockType, _ := blockMap["type"].(string)
			if blockType == "text" {
				if text, ok := blockMap["text"].(string); ok && text != "" {
					parts = append(parts, text)
				}
			}
		}
	}
	return strings.Join(parts, "\n")
}
