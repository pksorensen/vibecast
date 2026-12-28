package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/pksorensen/vibecast/internal/agent"
	"github.com/pksorensen/vibecast/internal/auth"
	"github.com/pksorensen/vibecast/internal/broadcast"
	"github.com/pksorensen/vibecast/internal/control"
	"github.com/pksorensen/vibecast/internal/hooks"
	"github.com/pksorensen/vibecast/internal/mcp"
	"github.com/pksorensen/vibecast/internal/session"
	"github.com/pksorensen/vibecast/internal/telemetry"
	"github.com/pksorensen/vibecast/internal/types"
	"github.com/pksorensen/vibecast/internal/util"
)

var debugLog = os.Getenv("VIBECAST_DEBUG") != ""

func tmuxPropagatedEnvironmentKeys() []string {
	return []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
		"OTEL_EXPORTER_OTLP_INSECURE",
		"OTEL_EXPORTER_OTLP_PROTOCOL",
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
		"OTEL_EXPORTER_OTLP_LOGS_PROTOCOL",
		"OTEL_SERVICE_NAME",
		"OTEL_RESOURCE_ATTRIBUTES",
		"OTEL_TRACES_EXPORTER",
		"OTEL_LOGS_EXPORTER",
		"OTEL_TRACES_EXPORT_INTERVAL",
		"OTEL_LOGS_EXPORT_INTERVAL",
		"CLAUDE_CODE_ENABLE_TELEMETRY",
		"CLAUDE_CODE_ENHANCED_TELEMETRY_BETA",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"ANTHROPIC_BASE_URL",
		// Codex env-key auth: the provider written from VIBECAST_CODEX_BASE_URL
		// (agent.CodexProviderTOML) reads its key from OPENAI_API_KEY.
		"OPENAI_API_KEY",
		"AGENTICS_COMMIT_BACK_URL",
		"AGENTICS_COMMIT_BACK_CREDENTIAL_KIND",
		"AGENTICS_COMMIT_BACK_TOKEN",
	}
}

func logDebug(format string, args ...interface{}) {
	if debugLog {
		fmt.Fprintf(os.Stderr, format, args...)
	}
}

// specFromEnv builds the agent-neutral LaunchSpec from the environment. It is the single
// boundary where vibecast reads the per-station launch configuration; the selected agent
// adapter turns the spec into native CLI flags.
func specFromEnv() agent.LaunchSpec {
	var plugins []string
	if dir := telemetry.PluginDir(); dir != "" {
		plugins = append(plugins, dir)
	}
	if extra := os.Getenv("VIBECAST_EXTRA_PLUGINS"); extra != "" {
		for _, dir := range strings.Split(extra, ":") {
			if dir = strings.TrimSpace(dir); dir != "" {
				plugins = append(plugins, dir)
			}
		}
	}
	return agent.LaunchSpec{
		Model:              os.Getenv("VIBECAST_CLAUDE_MODEL"),
		ModelTier:          os.Getenv("VIBECAST_CLAUDE_MODEL_TIER"),
		Effort:             os.Getenv("VIBECAST_CLAUDE_EFFORT"),
		SystemPromptFile:   os.Getenv("VIBECAST_APPEND_SYSTEM_PROMPT_FILE"),
		SystemPromptInline: os.Getenv("VIBECAST_APPEND_SYSTEM_PROMPT"),
		InitialPromptFile:  os.Getenv("VIBECAST_INITIAL_PROMPT_FILE"),
		PluginDirs:         plugins,
		JobMode:            os.Getenv("AGENTICS_JOB_MODE") == "1",
		EndWithTurn:        util.EndsWithTurn(),
	}
}

// diagnoseInitialPromptFile emits the OTEL "initial_prompt.missing" span (plus a stderr
// breadcrumb) when VIBECAST_INITIAL_PROMPT_FILE is set but missing or empty — the same
// observability the inline builder produced. The command-string decision to drop the
// positional arg lives in the agent adapter.
func diagnoseInitialPromptFile(file string) {
	if file == "" {
		return
	}
	info, err := os.Stat(file)
	if err == nil && info.Size() > 0 {
		return
	}
	_, span := telemetry.Tracer().Start(context.Background(), "vibecast.initial_prompt.missing",
		trace.WithAttributes(
			attribute.String("file", file),
			attribute.Bool("file.exists", err == nil),
		))
	if err != nil {
		span.SetAttributes(attribute.String("error", err.Error()))
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	} else {
		span.SetAttributes(attribute.Int64("file.size", info.Size()))
		missErr := fmt.Errorf("VIBECAST_INITIAL_PROMPT_FILE points to empty file: %s", file)
		span.RecordError(missErr)
		span.SetStatus(codes.Error, missErr.Error())
	}
	span.End()
	logDebug("[stream] VIBECAST_INITIAL_PROMPT_FILE=%s missing or empty (err=%v) — dropping --prompt arg\n", file, err)
	fmt.Fprintf(os.Stderr, "[initial-prompt-missing] file=%s exists=%t\n", file, err == nil)
}

// readAppendSystemPrompt returns the raw system prompt text for logging purposes.
func readAppendSystemPrompt() string {
	if file := os.Getenv("VIBECAST_APPEND_SYSTEM_PROMPT_FILE"); file != "" {
		if data, err := os.ReadFile(file); err == nil {
			return strings.TrimSpace(string(data))
		}
	}
	if prompt := os.Getenv("VIBECAST_APPEND_SYSTEM_PROMPT"); prompt != "" {
		return strings.TrimSpace(prompt)
	}
	return ""
}

// resolveWorkDir returns the directory Claude should start in.
// If VIBECAST_ALLOWED_DIRECTORIES is set, the first entry is used directly (job isolation).
// Otherwise falls back to git root detection.
func resolveWorkDir() string {
	allowedDirs := os.Getenv("VIBECAST_ALLOWED_DIRECTORIES")
	if allowedDirs != "" {
		parts := strings.SplitN(allowedDirs, ":", 2)
		if dir := strings.TrimSpace(parts[0]); dir != "" {
			return dir
		}
	}
	// Fallback: use git root
	if gitRoot, err := exec.Command("git", "rev-parse", "--show-toplevel").Output(); err == nil {
		return strings.TrimSpace(string(gitRoot))
	}
	return ""
}

// claudeUpdateOnce guarantees the update/pin runs at most once per vibecast
// process. A vibecast process serves a single broadcast session (one assembly
// line), so this freezes the Claude version for the whole line — every station
// and restart in the run uses the same binary, instead of drifting if a release
// lands mid-line.
var claudeUpdateOnce sync.Once

// claudeAutoUpdateDisabled reports whether the operator opted out of the
// auto-update-to-latest behavior via CLAUDE_AUTO_UPDATE_DISABLED.
func claudeAutoUpdateDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CLAUDE_AUTO_UPDATE_DISABLED"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ensureClaudeUpToDate keeps the agent runtime current before the first Claude
// spawn of a session. It is fail-open by design: any error (no network, a
// read-only global install, a slow registry) is logged and swallowed so a stale
// binary never turns into a failed broadcast.
//
// Behavior:
//   - CLAUDE_VERSION=x.y.z   → pin: install that exact version (`claude install x.y.z`).
//   - CLAUDE_AUTO_UPDATE_DISABLED=1 → skip entirely, use whatever is installed.
//   - otherwise (default)    → update to latest stable (`claude update`).
//
// Called from both spawn paths (SpawnPane and DoRestartClaude) but guarded by a
// sync.Once, so it actually runs only once per process.
func ensureClaudeUpToDate(claudePath string) {
	claudeUpdateOnce.Do(func() {
		pinVersion := strings.TrimSpace(os.Getenv("CLAUDE_VERSION"))

		// An explicit pin always wins, even if auto-update is "disabled" — the
		// operator asked for a specific version, honor it.
		if pinVersion == "" && claudeAutoUpdateDisabled() {
			logDebug("[claude-update] skipped: CLAUDE_AUTO_UPDATE_DISABLED set\n")
			return
		}

		var args []string
		mode := "update"
		if pinVersion != "" {
			args = []string{"install", pinVersion}
			mode = "pin"
		} else {
			args = []string{"update"}
		}

		ctx, span := telemetry.Tracer().Start(context.Background(), "vibecast.claude.autoupdate",
			trace.WithAttributes(
				attribute.String("claude.update.mode", mode),
				attribute.String("claude.update.pin_version", pinVersion),
			))
		defer span.End()

		// Bound the work so a hung registry can't stall the first spawn forever.
		runCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
		defer cancel()

		logDebug("[claude-update] running: claude %s\n", strings.Join(args, " "))
		out, err := exec.CommandContext(runCtx, claudePath, args...).CombinedOutput()
		trimmed := strings.TrimSpace(string(out))
		if len(trimmed) > 2000 {
			trimmed = trimmed[len(trimmed)-2000:]
		}
		span.SetAttributes(attribute.String("claude.update.output", trimmed))
		if err != nil {
			// Fail-open: log and continue with the installed binary.
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			logDebug("[claude-update] non-fatal failure (continuing with installed claude): %v\noutput:\n%s\n", err, trimmed)
			return
		}
		span.SetAttributes(attribute.Bool("claude.update.ok", true))
		logDebug("[claude-update] done (%s)\n", mode)
	})
}

// DoRestartClaude performs the actual restart logic.
// Kills the existing Claude process and respawns the pane with a fresh Claude.
func DoRestartClaude(sessionName string, resume bool, claudeSessionID string, paneId ...string) error {
	windowName := "main"
	if len(paneId) > 0 && paneId[0] != "" {
		windowName = paneId[0]
	}
	target := sessionName + ":" + windowName + ".0" // top pane (Claude), not the fkeybar
	logDebug("[restart] starting restart for target=%s\n", target)

	_, span := telemetry.Tracer().Start(context.Background(), "vibecast.claude.restart",
		trace.WithAttributes(
			attribute.String("tmux.session", sessionName),
			attribute.String("tmux.target", target),
			attribute.String("pane.window", windowName),
			attribute.String("claude.session_id", claudeSessionID),
			attribute.Bool("claude.resume", resume),
		))
	defer span.End()

	fail := func(err error) error {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}

	ad, err := agent.Selected()
	if err != nil {
		return fail(err)
	}
	binPath, err := exec.LookPath(ad.BinaryName())
	if err != nil {
		logDebug("[restart] %s not found: %v\n", ad.BinaryName(), err)
		return fail(fmt.Errorf("%s not found: %w", ad.BinaryName(), err))
	}
	if ad.Kind() == agent.KindClaude {
		ensureClaudeUpToDate(binPath)
	}

	spec := specFromEnv()
	diagnoseInitialPromptFile(spec.InitialPromptFile)
	var newCmd string
	if resume && claudeSessionID != "" {
		newCmd, err = ad.BuildResumeCommand(binPath, spec, claudeSessionID)
	} else {
		spec.AgentSessionID = claudeSessionID
		newCmd, err = ad.BuildCommand(binPath, spec)
	}
	if err != nil {
		return fail(err)
	}

	// cd to the job work dir (or git root if no isolation env var is set)
	if root := resolveWorkDir(); root != "" {
		newCmd = "cd " + root + " && " + newCmd
	}

	// Wrap so a fast-exiting claude leaves a visible rc line in the pane's capture
	// buffer instead of just letting tmux close the window silently.
	wrappedCmd := newCmd + `; rc=$?; printf '\n[claude] exited rc=%s\n' "$rc" 1>&2; exit $rc`
	span.SetAttributes(attribute.String("claude.command", newCmd))

	logDebug("[restart] respawning pane with: %s\n", newCmd)

	// respawn-pane -k kills the existing process and starts a new one in the same pane
	out, err := exec.Command("tmux", "respawn-pane", "-k", "-t", target,
		"sh", "-c", wrappedCmd).CombinedOutput()
	if err != nil {
		logDebug("[restart] respawn-pane failed: %v (output: %s)\n", err, string(out))
		span.SetAttributes(attribute.String("tmux.output", string(out)))

		// "can't find window" means there is no pane left to respawn into: the agent
		// exited while remain-on-exit was off for this window, and tmux took the whole
		// window with it. Recreating it is the difference between recovering and leaving
		// the session parked in the lobby answering nothing but "capture-pane error".
		if !strings.Contains(string(out), "can't find window") {
			return fail(fmt.Errorf("respawn-pane failed: %w", err))
		}
		logDebug("[restart] window %s is gone — recreating it\n", windowName)
		mk := exec.Command("tmux", "new-window", "-t", sessionName, "-n", windowName,
			"sh", "-c", wrappedCmd)
		mk.Env = append(os.Environ(), "HISTFILE=")
		if mkOut, mkErr := mk.CombinedOutput(); mkErr != nil {
			logDebug("[restart] new-window fallback failed: %v (output: %s)\n", mkErr, string(mkOut))
			span.SetAttributes(attribute.String("tmux.new_window_output", string(mkOut)))
			return fail(fmt.Errorf("respawn-pane failed (%w) and new-window fallback failed: %w", err, mkErr))
		}
		exec.Command("tmux", "set-option", "-t", sessionName+":"+windowName, "-w", "remain-on-exit", "on").Run()
		span.SetAttributes(attribute.Bool("tmux.window_recreated", true))
	}

	// Post-respawn sanity check: tmux respawn-pane returns 0 even when the new
	// command exits in milliseconds. The streaming session has remain-on-exit=on
	// so a dead pane stays around — we use #{pane_dead} to detect immediate exits
	// and capture the pane buffer for the span.
	time.Sleep(1 * time.Second)
	deadOut, deadErr := exec.Command("tmux", "display-message", "-t", target,
		"-p", "#{pane_dead}").Output()
	if deadErr != nil {
		// If the pane is missing entirely (e.g., remain-on-exit not applied to a
		// pre-existing session), fall back to a list-windows probe.
		winCheck, winErr := exec.Command("tmux", "list-windows", "-t", sessionName,
			"-F", "#{window_name}").Output()
		windows := strings.Split(strings.TrimSpace(string(winCheck)), "\n")
		if winErr == nil {
			span.SetAttributes(attribute.StringSlice("tmux.windows_after", windows))
		}
		logDebug("[restart] post-respawn display-message failed: %v (windows: %v)\n", deadErr, windows)
		return fail(fmt.Errorf("pane %q not found after respawn: %w", windowName, deadErr))
	}
	if strings.TrimSpace(string(deadOut)) == "1" {
		// Capture the last frame of the pane so the failure reason (claude's
		// error message, "command not found", etc.) lands in the span.
		paneCap, _ := exec.Command("tmux", "capture-pane", "-p", "-t", target).Output()
		captured := strings.TrimSpace(string(paneCap))
		if len(captured) > 2000 {
			captured = captured[len(captured)-2000:]
		}
		span.SetAttributes(attribute.String("pane.last_capture", captured))
		err := fmt.Errorf("pane %q died within 1s of respawn — claude exited immediately", windowName)
		logDebug("[restart] %v\npane capture (last 2KB):\n%s\n", err, captured)
		return fail(err)
	}

	span.SetAttributes(attribute.Bool("respawn.verified", true))
	logDebug("[restart] restart complete\n")
	return nil
}

// RestartClaude returns a tea.Cmd that restarts Claude.
func RestartClaude(sessionName string, resume bool, claudeSessionID string, activePaneId ...string) tea.Cmd {
	return func() tea.Msg {
		err := DoRestartClaude(sessionName, resume, claudeSessionID, activePaneId...)
		return types.ClaudeRestartedMsg{Err: err}
	}
}

// NotifyActivePaneChange sends an active_pane metadata message to viewers.
func NotifyActivePaneChange(panes []types.PaneInfo, activeIdx int) {
	if activeIdx >= len(panes) || len(panes) == 0 {
		return
	}
	metaMsg, _ := json.Marshal(map[string]interface{}{
		"type":   "active_pane",
		"paneId": panes[activeIdx].PaneId,
	})
	select {
	case panes[0].MetaCh <- metaMsg:
	default:
	}
}

// SelectWorkspaceWindow selects the most recently active tmux window
// that is not "info" or "help". Called as `vibecast select-workspace`.
func SelectWorkspaceWindow() {
	// Get all windows with activity timestamp, index, and name
	out, err := exec.Command("tmux", "list-windows", "-F", "#{window_activity} #{window_index} #{window_name}").Output()
	if err != nil {
		return
	}
	bestIdx := ""
	bestActivity := ""
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.SplitN(line, " ", 3)
		if len(parts) < 3 {
			continue
		}
		activity, idx, name := parts[0], parts[1], parts[2]
		if name == "info" || name == "help" {
			continue
		}
		if bestActivity == "" || activity > bestActivity {
			bestActivity = activity
			bestIdx = idx
		}
	}
	if bestIdx != "" {
		exec.Command("tmux", "select-window", "-t", ":"+bestIdx).Run()
	}
}

// BindFKeys binds F-keys at the tmux session level.
// F1 = toggle between info and workspace (pure tmux, no curl).
// F3/F4 = prev/next window (pure tmux).
// F2, F5, F6, F10 = control socket actions.
// In VS Code, uses Ctrl-b + number keys since F-keys are intercepted.
func BindFKeys(sessionName string) {
	sockPath := control.ControlSocketPath()
	inVSCode := os.Getenv("TERM_PROGRAM") == "vscode"

	// F1 toggle: if on info → go to most recent workspace, else → go to info.
	// F9 toggle: if on help → go to most recent workspace, else → go to help.
	// Uses `vibecast select-workspace` to avoid shell escaping issues in tmux bindings.
	//
	// All `run-shell` invocations redirect stdout+stderr to /dev/null because tmux's
	// run-shell captures any output and displays it in a copy-mode popup over the
	// active pane (so e.g. curl's `{"action":"stop","ok":true}` would flash on screen).
	vibecastPath, _ := os.Executable()
	selectWorkspace := fmt.Sprintf(`run-shell '%s select-workspace >/dev/null 2>&1'`, vibecastPath)

	toggleInfoCmd := fmt.Sprintf(`if-shell -F "#{==:#{window_name},info}" "%s" "select-window -t :info"`, selectWorkspace)
	toggleHelpCmd := fmt.Sprintf(`if-shell -F "#{==:#{window_name},help}" "%s" "select-window -t :help"`, selectWorkspace)

	// Actions that go through control socket
	curlAction := func(fkey string) string {
		return fmt.Sprintf("run-shell 'curl -s --unix-socket %s -X POST http://localhost/fkey?key=%s >/dev/null 2>&1'", sockPath, fkey)
	}

	// F3/F4 cycle only Coding Agent windows; "vibecast cycle-agent next|prev"
	// lists windows and skips the special info/help/control windows.
	cycleAgent := func(direction string) string {
		return fmt.Sprintf(`run-shell '%s cycle-agent %s >/dev/null 2>&1'`, vibecastPath, direction)
	}

	if inVSCode {
		// Ctrl-b + number keys
		exec.Command("tmux", "bind-key", "-T", "prefix", "1", toggleInfoCmd).Run()
		exec.Command("tmux", "bind-key", "-T", "prefix", "2", curlAction("f2")).Run()
		exec.Command("tmux", "bind-key", "-T", "prefix", "3", cycleAgent("prev")).Run()
		exec.Command("tmux", "bind-key", "-T", "prefix", "4", cycleAgent("next")).Run()
		exec.Command("tmux", "bind-key", "-T", "prefix", "5", curlAction("f5")).Run()
		exec.Command("tmux", "bind-key", "-T", "prefix", "6", curlAction("f6")).Run()
		exec.Command("tmux", "bind-key", "-T", "prefix", "9", toggleHelpCmd).Run()
		exec.Command("tmux", "bind-key", "-T", "prefix", "0", curlAction("f10")).Run()
	} else {
		// Raw F-keys (no prefix)
		exec.Command("tmux", "bind-key", "-n", "F1", toggleInfoCmd).Run()
		exec.Command("tmux", "bind-key", "-n", "F2", curlAction("f2")).Run()
		exec.Command("tmux", "bind-key", "-n", "F3", cycleAgent("prev")).Run()
		exec.Command("tmux", "bind-key", "-n", "F4", cycleAgent("next")).Run()
		exec.Command("tmux", "bind-key", "-n", "F5", curlAction("f5")).Run()
		exec.Command("tmux", "bind-key", "-n", "F6", curlAction("f6")).Run()
		exec.Command("tmux", "bind-key", "-n", "F9", toggleHelpCmd).Run()
		exec.Command("tmux", "bind-key", "-n", "F10", curlAction("f10")).Run()
	}
}

// SpawnFKeyBar splits a tmux window and runs fkeybar in the bottom pane (2 lines).
// Returns the tmux pane ID of the fkeybar pane.
func SpawnFKeyBar(sessionName, windowName, sessionID string) string {
	target := sessionName + ":" + windowName
	vibecastPath, err := os.Executable()
	if err != nil {
		logDebug("[fkeybar] failed to get executable path: %v\n", err)
		return ""
	}

	// Split window vertically, run fkeybar in bottom pane (2 lines high)
	// Pass TERM_PROGRAM so fkeybar can detect VS Code and show ^b prefix
	fkeybarCmd := vibecastPath + " fkeybar --session-id " + sessionID
	if tp := os.Getenv("TERM_PROGRAM"); tp != "" {
		fkeybarCmd = "TERM_PROGRAM=" + tp + " " + fkeybarCmd
	}
	cmd := exec.Command("tmux", "split-window", "-v", "-l", "2",
		"-t", target,
		"sh", "-c", fkeybarCmd,
	)
	if err := cmd.Run(); err != nil {
		logDebug("[fkeybar] failed to split window %s: %v\n", windowName, err)
		return ""
	}

	// Get the pane ID of the newly created fkeybar pane (it's the active pane after split)
	out, err := exec.Command("tmux", "display-message", "-t", target, "-p", "#{pane_id}").Output()
	fkeybarPaneID := strings.TrimSpace(string(out))
	if err != nil || fkeybarPaneID == "" {
		logDebug("[fkeybar] failed to get fkeybar pane ID\n")
	}

	// Return focus to the top pane (Claude) — pane index 0 in this window
	exec.Command("tmux", "select-pane", "-t", target+".0").Run()

	return fkeybarPaneID
}

// paneDimensions returns the configured pane width and height (cols, rows) as strings.
// Defaults to 150x50; override via VIBECAST_PANE_COLS / VIBECAST_PANE_ROWS env vars.
func paneDimensions() (string, string) {
	cols, rows := "150", "50"
	if v := os.Getenv("VIBECAST_PANE_COLS"); v != "" {
		cols = v
	}
	if v := os.Getenv("VIBECAST_PANE_ROWS"); v != "" {
		rows = v
	}
	return cols, rows
}

// maybeStartChatChannel opens the Operator Chat Channel (chat-session:v1) for the main
// pane when AGENTICS_CHAT_SESSION=1 and a job id is present. Started at most once per
// stream (guarded by SharedStatus.ChatChannelStarted). No-op for aux panes or when the
// feature flag / job id is absent, so the default single-agent broadcast is unchanged.
func maybeStartChatChannel(sessionID, paneId string, status *types.SharedStatus) {
	if paneId != "main" || os.Getenv("AGENTICS_CHAT_SESSION") != "1" {
		return
	}
	jobID := os.Getenv("AGENTICS_JOB_ID")
	if jobID == "" || status == nil {
		return
	}
	status.Mu.Lock()
	if status.ChatChannelStarted {
		status.Mu.Unlock()
		return
	}
	status.ChatChannelStarted = true
	status.Mu.Unlock()
	go broadcast.ConnectChatChannel(jobID, sessionID, paneId, status)
}

// seedAgentConfig runs the selected agent's config-seed (codex: an isolated CODEX_HOME with
// hooks.json + config.toml MCP/trust + workspace trust; claude/pi: no-op) and publishes the
// returned env onto the tmux session so the agent pane picks it up. Called from BOTH StartStream
// and ResumeStream's respawn branch — the latter is why a fresh `vibecast --resume` process after
// a crash still seeds codex (SpawnPane launches the agent but does not seed).
//
// The load-bearing propagation is the `tmux set-environment` call: `tmux new-window` inherits the
// SESSION environment, NOT this process's env (see the note at StartStream's OTEL block), so a
// bare os.Setenv would never reach the pane. The os.Setenv here only gives the vibecast process
// itself a consistent view for any subsequent same-process Start/Resume (idempotency), where
// codexHomeIsVibecastSeeded then detects the already-seeded home and no-ops. A seed error is
// logged, not fatal (the agent still launches, degraded). The conformance harness pre-seeds
// CODEX_HOME, which Prepare detects and reuses, so this is a no-op there.
func seedAgentConfig(sessionName string) {
	ad, err := agent.Selected()
	if err != nil {
		logDebug("[stream] agent.Selected: %v\n", err)
		return
	}
	baseDir := os.Getenv("VIBECAST_HOME")
	if baseDir == "" {
		baseDir, _ = os.Getwd()
	}
	vibecastPath, _ := os.Executable()
	seedEnv, perr := ad.Prepare(agent.PrepareInput{
		BaseDir:      baseDir,
		Workspace:    resolveWorkDir(),
		VibecastBin:  vibecastPath,
		VibecastHome: os.Getenv("VIBECAST_HOME"),
		StateDir:     os.Getenv("VIBECAST_AGENT_STATE_DIR"),
	})
	if perr != nil {
		logDebug("[stream] %s Prepare: %v\n", ad.Kind(), perr)
	}
	for k, v := range seedEnv {
		os.Setenv(k, v)
		exec.Command("tmux", "set-environment", "-t", sessionName, k, v).Run()
	}
}

// SpawnPane creates a new tmux window, starts ttyd, launches Claude, and begins broadcast relay.
func SpawnPane(sessionName, sessionID, paneId, name string, status *types.SharedStatus, claudeResumeID string) (*types.PaneInfo, error) {
	claudeSessionID, err := newAgentSessionID(claudeResumeID)
	if err != nil {
		return nil, err
	}
	return spawnPane(sessionName, sessionID, paneId, name, status, claudeSessionID, claudeResumeID)
}

// newAgentSessionID picks the agent's session id for a launch. A resume keeps the known id.
//
// Discover-identity agents (e.g. codex) generate their own session id at first turn and
// surface it via the SessionStart hook; a pre-assigned id would be bogus (the agent never
// uses it). For a fresh launch it is EMPTY, so the hook's write-back
// (session.RecordDiscoveredSessionID) fills in the real id.
func newAgentSessionID(claudeResumeID string) (string, error) {
	if claudeResumeID != "" {
		return claudeResumeID, nil
	}
	ad, err := agent.Selected()
	if err != nil {
		return "", err
	}
	if ad.DiscoversOwnSessionID() {
		return "", nil
	}
	return util.GenerateUUIDv4(), nil
}

func spawnPane(sessionName, sessionID, paneId, name string, status *types.SharedStatus, claudeSessionID, claudeResumeID string) (*types.PaneInfo, error) {
	ad, err := agent.Selected()
	if err != nil {
		return nil, err
	}
	logDebug("[pane:%s] session ID: %q (resume=%v, discover=%v)\n", paneId, claudeSessionID, claudeResumeID != "", ad.DiscoversOwnSessionID())

	// Build the command to run directly in the tmux window (no shell prompt visible)
	var windowCmd string
	binPath, lookErr := exec.LookPath(ad.BinaryName())
	if lookErr != nil {
		windowCmd = "echo 'Welcome to Agentic Live! " + ad.BinaryName() + " not found - using bash.' && exec bash"
	} else {
		if ad.Kind() == agent.KindClaude {
			ensureClaudeUpToDate(binPath)
		}
		spec := specFromEnv()
		diagnoseInitialPromptFile(spec.InitialPromptFile)
		if claudeResumeID != "" {
			windowCmd, err = ad.BuildResumeCommand(binPath, spec, claudeResumeID)
		} else {
			spec.AgentSessionID = claudeSessionID
			windowCmd, err = ad.BuildCommand(binPath, spec)
		}
		if err != nil {
			return nil, err
		}
	}

	// cd to the job work dir (or git root if no isolation env var is set)
	if root := resolveWorkDir(); root != "" {
		windowCmd = "cd " + root + " && " + windowCmd
	}

	// Create window with Claude as the initial command — no shell prompt visible.
	// Window inherits the session's fixed size (set via new-session -x/-y in StartStream).
	cmd := exec.Command("tmux", "new-window", "-t", sessionName, "-n", paneId,
		"sh", "-c", windowCmd)
	cmd.Env = append(os.Environ(), "HISTFILE=") // suppress shell history echoing
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("failed to create tmux window %s: %w", paneId, err)
	}

	// remain-on-exit is a WINDOW option. StartStream sets it with
	// `set-option -t <session>`, which tmux applies to that session's *current* window —
	// so it landed on "info" and never on the agent window created here. The consequence
	// was invisible until the agent exited: tmux removed this window outright, the pane
	// the broadcaster was reading disappeared, ttyd fell back to the lobby, and the
	// post-login restart then failed with "can't find window: main". Setting it on the
	// window by name keeps a dead pane (and its exit output) on screen instead.
	exec.Command("tmux", "set-option", "-t", sessionName+":"+paneId, "-w", "remain-on-exit", "on").Run()

	// Spawn fkeybar in a bottom split pane only when VIBECAST_STREAM_FULL_WINDOW=1.
	// By default (stream-pane-only mode) the split is omitted so viewers see only
	// the Claude pane. Broadcaster F-key bindings remain active at the tmux session
	// level regardless.
	if os.Getenv("VIBECAST_STREAM_FULL_WINDOW") == "1" {
		fkeybarPaneID := SpawnFKeyBar(sessionName, paneId, sessionID)
		if fkeybarPaneID != "" && status != nil {
			status.Mu.Lock()
			status.FKeyBarPaneIDs = append(status.FKeyBarPaneIDs, fkeybarPaneID)
			status.Mu.Unlock()
		}
	}

	ttydPort, err := util.FindFreePort()
	if err != nil {
		return nil, fmt.Errorf("failed to find free port for ttyd: %w", err)
	}

	// Extract the tmux socket path from $TMUX (format: socket_path,pid,session_id)
	// before stripping it from ttyd's env. The main vibecast session lives on a
	// dedicated socket; ttyd's bash must use the same socket so the group session
	// can reference it. Without -S, tmux defaults to the default socket and
	// cross-socket window references ("can't find window: main") fail.
	socketFlag := ""

	if tmuxEnv := os.Getenv("TMUX"); tmuxEnv != "" {
		if parts := strings.SplitN(tmuxEnv, ",", 2); len(parts) > 0 && parts[0] != "" {
			socketFlag = fmt.Sprintf("-S '%s' ", parts[0])
		}
	}

	groupSession := sessionName + "-ttyd-" + paneId
	ttydCmd := exec.Command("ttyd",
		"--port", fmt.Sprintf("%d", ttydPort),
		"bash", "-c",
		fmt.Sprintf(
			// Kill any stale group session by the same name before creating a new one,
			// then create a grouped session on the same dedicated tmux socket as the
			// main vibecast session. Using -S ensures window references work correctly.
			// Hide the status bar on the group session: viewers don't need it, and
			// without this they'd see tmux's default green status bar (window list +
			// pane title + clock) since group sessions have their own session-scoped
			// options independent of the main vibecast session.
			`tmux %[1]skill-session -t '%[2]s' 2>/dev/null; tmux %[1]snew-session -d -t '%[3]s' -s '%[2]s' && tmux %[1]sset-option -t '%[2]s' status off && tmux %[1]sselect-window -t '%[2]s:%[4]s' && tmux %[1]sattach -t '%[2]s'`,
			socketFlag, groupSession, sessionName, paneId,
		),
	)
	// Strip $TMUX so ttyd's bash can run "tmux attach" without tmux refusing to nest sessions.
	ttydCmd.Env = util.FilterEnv(os.Environ(), "TMUX")
	if err := ttydCmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start ttyd for pane %s: %w", paneId, err)
	}

	time.Sleep(500 * time.Millisecond)

	metaCh := make(chan []byte, 16)

	go broadcast.ConnectBroadcast(sessionID, status, metaCh, ttydPort, paneId)

	maybeStartChatChannel(sessionID, paneId, status)

	// Update pane tracking in SharedStatus
	if status != nil {
		status.Mu.Lock()
		status.Panes = append(status.Panes, types.PaneStatus{
			PaneId: paneId,
			Name:   name,
			Active: true,
		})
		status.Mu.Unlock()
		status.BroadcastEvent(fmt.Sprintf(`{"type":"pane_added","paneId":"%s","name":"%s"}`, paneId, name))
	}

	return &types.PaneInfo{
		PaneId:          paneId,
		Name:            name,
		TmuxWindow:      paneId,
		TtydPort:        ttydPort,
		TtydPID:         ttydCmd.Process.Pid,
		ClaudeSessionID: claudeSessionID,
		MetaCh:          metaCh,
		Active:          true,
		Done:            make(chan struct{}),
	}, nil
}

// streamError records the error on the span and returns a StreamErrorMsg.
func streamError(span trace.Span, err error) types.StreamErrorMsg {
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
	logDebug("[stream] error: %v\n", err)
	return types.StreamErrorMsg{Err: err}
}

// StartStream creates a new broadcast session.
func StartStream(promptSharing, shareProjectInfo bool, projectName string, resumeSessionID string, broadcastID string, claudeResumeID string, status *types.SharedStatus) tea.Cmd {
	return func() tea.Msg {
		sessionID := resumeSessionID
		if sessionID == "" {
			sessionID = util.GenerateSessionID()
		}
		if broadcastID == "" {
			broadcastID = sessionID
		}

		streamCtx, span := telemetry.Tracer().Start(context.Background(), "vibecast.stream.start",
			trace.WithAttributes(
				attribute.String("session.id", sessionID),
				attribute.String("broadcast.id", broadcastID),
				attribute.Bool("stream.resumed", resumeSessionID != ""),
			))
		defer span.End()

		sessionName := "vibecast-" + sessionID
		serverHost := util.GetServerHost()
		span.SetAttributes(attribute.String("server.host", serverHost))

		status.Mu.Lock()
		status.ServerHost = serverHost
		status.BroadcastID = broadcastID
		status.RestartClaude = DoRestartClaude
		status.Mu.Unlock()

		session.CleanStaleSessions()

		if out, err := exec.Command("tmux", "list-sessions", "-F", "#{session_name}").Output(); err == nil {
			prefix := sessionName + "-ttyd-"
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if strings.HasPrefix(line, prefix) {
					exec.Command("tmux", "kill-session", "-t", line).Run()
				}
			}
		}
		exec.Command("tmux", "kill-session", "-t", sessionName).Run()

		// Create streaming tmux session with "info" window running fkeybar --info
		vibecastPath, _ := os.Executable()
		infoCmd := vibecastPath + " fkeybar --info --session-id " + sessionID
		if tp := os.Getenv("TERM_PROGRAM"); tp != "" {
			infoCmd = "TERM_PROGRAM=" + tp + " " + infoCmd
		}
		// Use -c to set the session's default directory so new windows (Claude panes) inherit it.
		// -x/-y pin the session (and all its windows) to a fixed size so every viewer sees the
		// same width regardless of the broadcaster's terminal dimensions.
		sessionDir, _ := os.Getwd()
		sessionCols, sessionRows := paneDimensions()
		cmd := exec.Command("tmux", "new-session", "-d", "-s", sessionName, "-c", sessionDir,
			"-x", sessionCols, "-y", sessionRows, "-n", "info",
			"sh", "-c", infoCmd)
		if err := cmd.Run(); err != nil {
			return streamError(span, fmt.Errorf("failed to create tmux session: %w", err))
		}

		// Seed the selected agent's isolated config home (codex: CODEX_HOME with hooks + MCP +
		// trust; claude/pi: no-op) so it fires vibecast's lifecycle hooks and can call the MCP
		// completion tools. See seedAgentConfig — set-environment is the load-bearing propagation.
		seedAgentConfig(sessionName)

		exec.Command("tmux", "set-environment", "-t", sessionName, "VIBECAST_SESSION_ID", sessionID).Run()
		exec.Command("tmux", "set-environment", "-t", sessionName, "VIBECAST_BROADCAST_ID", broadcastID).Run()
		// Propagate W3C traceparent for this stream so hook subprocesses create child spans.
		if tp := telemetry.TraceparentFromContext(streamCtx); tp != "" {
			exec.Command("tmux", "set-environment", "-t", sessionName, "TRACEPARENT", tp).Run()
		}
		// Propagate OTEL env vars so Claude (spawned in a new tmux window) also sends telemetry.
		// tmux new-window inherits the session global env, not the calling process env.
		// Signal-specific endpoint vars (OTEL_EXPORTER_OTLP_TRACES_ENDPOINT etc.) are required
		// by Claude Code in addition to the generic OTEL_EXPORTER_OTLP_ENDPOINT used by vibecast.
		// Claude is spawned through tmux, whose server environment can predate
		// vibecast. The list includes provider configuration as well as telemetry;
		// otherwise API-key/gateway jobs fall back to the interactive login flow.
		for _, key := range tmuxPropagatedEnvironmentKeys() {
			if val := os.Getenv(key); val != "" {
				exec.Command("tmux", "set-environment", "-t", sessionName, key, val).Run()
			}
		}
		// Append vibecast.stream_id to OTEL_RESOURCE_ATTRIBUTES so Claude's telemetry
		// (which runs in this tmux session) gets associated with the correct session in
		// Next.js. Must happen AFTER the OTEL_RESOURCE_ATTRIBUTES propagation above.
		{
			sessionAttr := "vibecast.stream_id=" + sessionID
			updated := sessionAttr
			if existing := os.Getenv("OTEL_RESOURCE_ATTRIBUTES"); existing != "" {
				updated = existing + "," + sessionAttr
			}
			os.Setenv("OTEL_RESOURCE_ATTRIBUTES", updated)
			exec.Command("tmux", "set-environment", "-t", sessionName, "OTEL_RESOURCE_ATTRIBUTES", updated).Run()
		}
		// Propagate VIBECAST_HOME so hooks/sessions resolve to the correct .vibecast directory
		if vh := os.Getenv("VIBECAST_HOME"); vh != "" {
			exec.Command("tmux", "set-environment", "-t", sessionName, "VIBECAST_HOME", vh).Run()
		}
		// Propagate VIBECAST_BIN so plugin hooks can find the vibecast binary
		if exePath, err := os.Executable(); err == nil {
			exec.Command("tmux", "set-environment", "-t", sessionName, "VIBECAST_BIN", exePath).Run()
		}
		if tp := os.Getenv("TERM_PROGRAM"); tp != "" {
			exec.Command("tmux", "set-environment", "-t", sessionName, "TERM_PROGRAM", tp).Run()
		}
		if vep := os.Getenv("VIBECAST_EXTRA_PLUGINS"); vep != "" {
			exec.Command("tmux", "set-environment", "-t", sessionName, "VIBECAST_EXTRA_PLUGINS", vep).Run()
		}
		if vasp := os.Getenv("VIBECAST_APPEND_SYSTEM_PROMPT"); vasp != "" {
			exec.Command("tmux", "set-environment", "-t", sessionName, "VIBECAST_APPEND_SYSTEM_PROMPT", vasp).Run()
		}
		if vaspf := os.Getenv("VIBECAST_APPEND_SYSTEM_PROMPT_FILE"); vaspf != "" {
			exec.Command("tmux", "set-environment", "-t", sessionName, "VIBECAST_APPEND_SYSTEM_PROMPT_FILE", vaspf).Run()
		}
		if ipf := os.Getenv("VIBECAST_INITIAL_PROMPT_FILE"); ipf != "" {
			exec.Command("tmux", "set-environment", "-t", sessionName, "VIBECAST_INITIAL_PROMPT_FILE", ipf).Run()
		}
		if kbPin := os.Getenv("VIBECAST_KEYBOARD_PIN"); kbPin != "" {
			exec.Command("tmux", "set-environment", "-t", sessionName, "VIBECAST_KEYBOARD_PIN", kbPin).Run()
		}
		for _, key := range []string{
			"AGENTICS_JOB_ID",
			"AGENTICS_TOKEN",
			"AGENTICS_REPO_TOKEN",
			"AGENTICS_BASE_URL",
			"AGENTICS_OWNER",
			"AGENTICS_PROJECT_NAME",
			"AGENTICS_JOB_MODE",
			"AGENTICS_END_WITH_TURN",
			"AGENTICS_AUTO_GIT",
			"AGENTICS_COMMIT_MESSAGE_HINT",
			"AGENTICS_PROXY_URL",
			"AGENTICS_PROXY_SOCKET",
			"AGENTICS_PROXY_TOKEN",
		} {
			if val := os.Getenv(key); val != "" {
				exec.Command("tmux", "set-environment", "-t", sessionName, key, val).Run()
			}
		}
		if stageGitURL := os.Getenv("STAGE_GIT_URL"); stageGitURL != "" {
			exec.Command("tmux", "set-environment", "-t", sessionName, "STAGE_GIT_URL", stageGitURL).Run()
			exec.Command("tmux", "set-environment", "-t", sessionName, "STAGE_GIT_TOKEN", os.Getenv("STAGE_GIT_TOKEN")).Run()
			exec.Command("tmux", "set-environment", "-t", sessionName, "STAGE_DIR", os.Getenv("STAGE_DIR")).Run()
		}
		exec.Command("tmux", "set-option", "-t", sessionName, "window-size", "largest").Run()
		// Keep dead panes around so we can see Claude's exit output instead of the
		// window vanishing and ttyd falling back to the lobby fkeybar. The post-respawn
		// check in DoRestartClaude uses #{pane_dead} to detect immediate exits.
		//
		// This is a window option, so it covers only the window that exists right now.
		// Windows created later — the agent's, above all — set it themselves in SpawnPane;
		// don't be tempted to fold the two into one `-g -w`, which would change
		// remain-on-exit for every session on the tmux server, including a developer's own.
		exec.Command("tmux", "set-option", "-t", sessionName, "-w", "remain-on-exit", "on").Run()
		exec.Command("tmux", "set-option", "-t", sessionName, "status", "on").Run()
		// Subtle status bar — terminal default bg, brand red dot for LIVE, readable gray for the rest.
		// Using 256-color codes instead of hex so it renders on terminals without truecolor.
		// status-interval=5 makes #() shell-format substitutions refresh every 5 s (default is 15 s).
		exec.Command("tmux", "set-option", "-t", sessionName, "status-style", "bg=default,fg=colour250").Run()
		exec.Command("tmux", "set-option", "-t", sessionName, "status-interval", "5").Run()
		exec.Command("tmux", "set-option", "-t", sessionName, "status-left", " #[fg=colour196,bold]●#[default,fg=colour208,bold] AGENTICS LIVE#[default,fg=colour250] ").Run()
		exec.Command("tmux", "set-option", "-t", sessionName, "status-left-length", "50").Run()
		exec.Command("tmux", "set-option", "-t", sessionName, "status-right",
			fmt.Sprintf(" #[fg=colour208,bold]#(%s viewers)#[default,fg=colour250] viewers  •  F10 stop  •  Ctrl-b d detach ", vibecastPath)).Run()
		exec.Command("tmux", "set-option", "-t", sessionName, "status-right-length", "80").Run()
		exec.Command("tmux", "set-option", "-t", sessionName, "status-justify", "centre").Run()

		// Create "help" window running fkeybar --help-screen
		helpCmd := vibecastPath + " fkeybar --help-screen"
		if tp := os.Getenv("TERM_PROGRAM"); tp != "" {
			helpCmd = "TERM_PROGRAM=" + tp + " " + helpCmd
		}
		exec.Command("tmux", "new-window", "-t", sessionName, "-n", "help",
			"sh", "-c", helpCmd).Run()
		// Switch back to info window (new-window switches focus)
		exec.Command("tmux", "select-window", "-t", sessionName+":info").Run()

		// Bind F-keys at the tmux session level
		BindFKeys(sessionName)

		if authConfig, err := auth.FetchAuthConfig(serverHost); err == nil {
			if authConfig.AuthRequired {
				if _, _, authErr := auth.GetStreamingToken(); authErr != nil {
					return streamError(span, fmt.Errorf("authentication required — run 'vibecast login' first"))
				}
			}
		}

		refreshCtx, refreshCancel := context.WithCancel(context.Background())
		_ = refreshCancel
		go auth.StartTokenRefreshLoop(refreshCtx)

		// Call session-event BEFORE SpawnPane so OTEL env vars are set
		// in the tmux session before Claude inherits them
		pinCode := ""
		{
			apiURL := util.ServerURL(serverHost, "/api/lives/session-event")

			eventBody := map[string]interface{}{
				"sessionId":   sessionID,
				"broadcastId": broadcastID,
				"event":       "start",
				"attributes":  status.Attrs,
			}
			if token, claims, err := auth.GetStreamingToken(); err == nil && token != "" && claims != nil {
				eventBody["user"] = claims
			}
			bodyBytes, _ := json.Marshal(eventBody)
			resp, err := util.PostLivesJSON(apiURL, bodyBytes)
			if err == nil {
				defer resp.Body.Close()
				var result struct {
					OK  bool              `json:"ok"`
					Pin string            `json:"pin"`
					Env map[string]string `json:"env"`
				}
				if json.NewDecoder(resp.Body).Decode(&result) == nil && result.Pin != "" {
					pinCode = result.Pin
				}
				// Propagate OTEL env vars to tmux session so Claude Code inherits them.
				// The server builds URLs from its own host header (e.g. localhost:PORT).
				// Rewrite localhost/127.0.0.1 to serverHost so telemetry works from
				// inside containers where localhost != the host machine.
				for k, v := range result.Env {
					// If a runner (or caller) already set OTEL_EXPORTER_OTLP_ENDPOINT,
					// skip the server-provided value — the runner acts as an OTLP proxy
					// that fans out to both Aspire and Next.js, so we must not override it.
					if k == "OTEL_EXPORTER_OTLP_ENDPOINT" && os.Getenv(k) != "" {
						logDebug("[stream] skipping %s override (runner proxy already set)\n", k)
						continue
					}
					// Merge OTEL_RESOURCE_ATTRIBUTES: append server-provided attrs to any
					// existing value (e.g. job.id,run.id,task.id set by the runner).
					if k == "OTEL_RESOURCE_ATTRIBUTES" {
						if existing := os.Getenv(k); existing != "" {
							v = existing + "," + v
						}
					}
					if strings.Contains(v, "://localhost") || strings.Contains(v, "://127.0.0.1") {
						if parsed, err := url.Parse(v); err == nil {
							parsed.Host = util.ServerHostPort(serverHost)
							v = parsed.String()
						}
					}
					os.Setenv(k, v)
					exec.Command("tmux", "set-environment", "-t", sessionName, k, v).Run()
					logDebug("[stream] set env %s=%s\n", k, v)
				}
				// Inject MCP for any plugins that were requested — env vars come from result.Env above.
				if len(status.PluginNames) > 0 {
					exePath, _ := os.Executable()
					for _, p := range status.PluginNames {
						mcp.InjectPluginMCP(p, exePath, result.Env)
					}
				}
			}
			if pinCode == "" {
				logDebug("[stream] warning: could not get PIN from server\n")
			} else {
				logDebug("[stream] got PIN: %s\n", pinCode)
			}
		}

		status.Mu.Lock()
		status.PinCode = pinCode
		status.Mu.Unlock()

		claudeSessionID, err := newAgentSessionID(claudeResumeID)
		if err != nil {
			return streamError(span, err)
		}

		cwd, _ := os.Getwd()
		if gitRoot, err := exec.Command("git", "rev-parse", "--show-toplevel").Output(); err == nil {
			cwd = strings.TrimSpace(string(gitRoot))
		}
		projName := util.GetProjectName(projectName)
		projOwner := util.GetProjectOwner()
		sf := types.SessionFile{
			SessionID:       sessionID,
			BroadcastID:     broadcastID,
			ServerHost:      serverHost,
			Workspace:       cwd,
			Owner:           projOwner,
			Project:         projName,
			StartedAt:       time.Now().Unix(),
			PID:             os.Getpid(),
			ClaudeSessionID: claudeSessionID,
			Panes: []types.SessionFilePaneEntry{
				{PaneID: "main", ClaudeSessionID: claudeSessionID},
			},
		}
		// Before the agent starts: its SessionStart hook finds the stream through this file, and
		// gives up without it. Never written again here, since the hook may have added the id.
		if err := session.WriteSessionFile(sf); err != nil {
			logDebug("[stream] could not write the session file: %v\n", err)
		}

		mainPane, err := spawnPane(sessionName, sessionID, "main", "Main", status, claudeSessionID, claudeResumeID)
		if err != nil {
			session.DeleteSessionFile(sessionID)
			return streamError(span, fmt.Errorf("failed to spawn main pane: %w", err))
		}

		// Switch to info window so broadcaster sees PIN/join code first
		exec.Command("tmux", "select-window", "-t", sessionName+":info").Run()

		metaCh := mainPane.MetaCh

		if shareProjectInfo {
			go func() {
				time.Sleep(2 * time.Second)
				payload := map[string]interface{}{
					"type":      "metadata",
					"subtype":   "stream_info",
					"owner":     projOwner,
					"project":   projName,
					"workspace": cwd,
					"startedAt": sf.StartedAt,
				}
				if sp := readAppendSystemPrompt(); sp != "" {
					payload["systemPrompt"] = sp
				}
				streamInfo, _ := json.Marshal(payload)
				metaCh <- streamInfo
			}()
		}

		// Broadcast capabilities (keyboard enabled if PIN is configured)
		go func() {
			time.Sleep(3 * time.Second)
			caps := map[string]interface{}{
				"type":     "metadata",
				"subtype":  "capabilities",
				"keyboard": os.Getenv("VIBECAST_KEYBOARD_PIN") != "",
			}
			capsJson, _ := json.Marshal(caps)
			metaCh <- capsJson
		}()

		viewerURL := util.BuildViewerURL(serverHost, broadcastID)

		return types.StreamStartedMsg{
			SessionID:       sessionID,
			BroadcastID:     broadcastID,
			URL:             viewerURL,
			PID:             mainPane.TtydPID,
			TtydPort:        mainPane.TtydPort,
			MetaCh:          metaCh,
			ClaudeSessionID: claudeSessionID,
			PinCode:         pinCode,
			MainPane:        mainPane,
		}
	}
}

// ResumeStream resumes a previous broadcast session.
func ResumeStream(sessionID string, status *types.SharedStatus) tea.Cmd {
	return func() tea.Msg {
		sessionName := "vibecast-" + sessionID

		_, span := telemetry.Tracer().Start(context.Background(), "vibecast.stream.resume",
			trace.WithAttributes(attribute.String("session.id", sessionID)))
		defer span.End()

		serverHost := util.GetServerHost()
		span.SetAttributes(attribute.String("server.host", serverHost))

		status.Mu.Lock()
		status.ServerHost = serverHost
		status.Mu.Unlock()

		if authConfig, err := auth.FetchAuthConfig(serverHost); err == nil {
			if authConfig.AuthRequired {
				if _, _, authErr := auth.GetStreamingToken(); authErr != nil {
					return streamError(span, fmt.Errorf("authentication required — run 'vibecast login' first"))
				}
			}
		}

		refreshCtx, refreshCancel := context.WithCancel(context.Background())
		_ = refreshCancel // will be cancelled when process exits
		go auth.StartTokenRefreshLoop(refreshCtx)

		pinCode := ""
		var serverClaudeSessionID string
		var serverProject, serverWorkspace string
		var serverStartedAt int64
		var serverEnv map[string]string
		{
			apiURL := util.ServerURL(serverHost, "/api/lives/session-event")
			eventBody := map[string]interface{}{
				"sessionId": sessionID,
				"event":     "start",
			}
			if token, claims, err := auth.GetStreamingToken(); err == nil && token != "" && claims != nil {
				eventBody["user"] = claims
			}
			bodyBytes, _ := json.Marshal(eventBody)
			resp, err := util.PostLivesJSON(apiURL, bodyBytes)
			if err == nil {
				defer resp.Body.Close()
				var result struct {
					OK              bool              `json:"ok"`
					Pin             string            `json:"pin"`
					ClaudeSessionID *string           `json:"claudeSessionId"`
					Project         *string           `json:"project"`
					Workspace       *string           `json:"workspace"`
					StartedAt       *int64            `json:"startedAt"`
					Env             map[string]string `json:"env"`
				}
				if json.NewDecoder(resp.Body).Decode(&result) == nil {
					pinCode = result.Pin
					if result.ClaudeSessionID != nil {
						serverClaudeSessionID = *result.ClaudeSessionID
					}
					if result.Project != nil {
						serverProject = *result.Project
					}
					if result.Workspace != nil {
						serverWorkspace = *result.Workspace
					}
					if result.StartedAt != nil {
						serverStartedAt = *result.StartedAt
					}
					serverEnv = result.Env
				}
				// Set env vars in current process so SpawnPane inherits them
				for k, v := range serverEnv {
					if k == "OTEL_RESOURCE_ATTRIBUTES" {
						if existing := os.Getenv(k); existing != "" {
							v = existing + "," + v
						}
					}
					os.Setenv(k, v)
					logDebug("[resume] set env %s=%s\n", k, v)
				}
			}
			if pinCode == "" {
				logDebug("[resume] warning: could not get PIN from server\n")
			}
		}

		status.Mu.Lock()
		status.PinCode = pinCode
		status.Mu.Unlock()

		tmuxAlive := exec.Command("tmux", "has-session", "-t", sessionName).Run() == nil

		sfPath := filepath.Join(session.SessionsDir(), sessionID+".json")
		sf, err := session.ReadSessionFile(sfPath)
		if err != nil {
			logDebug("[resume] no local session file — using server data\n")
			sf = &types.SessionFile{
				SessionID:  sessionID,
				ServerHost: serverHost,
				Project:    serverProject,
				Workspace:  serverWorkspace,
				StartedAt:  serverStartedAt,
				Panes:      []types.SessionFilePaneEntry{{PaneID: "main"}},
			}
			if sf.StartedAt == 0 {
				sf.StartedAt = time.Now().Unix()
			}
			if serverClaudeSessionID != "" {
				sf.ClaudeSessionID = serverClaudeSessionID
				sf.Panes = []types.SessionFilePaneEntry{{PaneID: "main", ClaudeSessionID: serverClaudeSessionID}}
				logDebug("[resume] recovered Claude session ID from server: %s\n", serverClaudeSessionID)
			} else if !tmuxAlive {
				logDebug("[resume] warning: no Claude session ID — Claude will start fresh\n")
			}
		}

		paneEntries := sf.Panes
		if len(paneEntries) == 0 {
			paneEntries = []types.SessionFilePaneEntry{{PaneID: "main"}}
		}

		// Before any agent starts, for the same reason as in StartStream.
		sf.PID = os.Getpid()
		sf.ServerHost = serverHost
		session.WriteSessionFile(*sf)

		var mainPane *types.PaneInfo

		if tmuxAlive {
			logDebug("[resume] tmux session %s is alive — reattaching\n", sessionName)

			// Propagate OTEL env vars to existing tmux session
			for k, v := range serverEnv {
				exec.Command("tmux", "set-environment", "-t", sessionName, k, v).Run()
			}
			// Ensure vibecast.stream_id is in OTEL_RESOURCE_ATTRIBUTES
			{
				sessionAttr := "vibecast.stream_id=" + sessionID
				existing := os.Getenv("OTEL_RESOURCE_ATTRIBUTES")
				if v, ok := serverEnv["OTEL_RESOURCE_ATTRIBUTES"]; ok && existing == "" {
					existing = v
				}
				updated := sessionAttr
				if existing != "" {
					updated = existing + "," + sessionAttr
				}
				exec.Command("tmux", "set-environment", "-t", sessionName, "OTEL_RESOURCE_ATTRIBUTES", updated).Run()
			}

			// Bind F-keys at the tmux session level
			BindFKeys(sessionName)

			for _, pe := range paneEntries {
				target := sessionName + ":" + pe.PaneID

				if err := exec.Command("tmux", "select-window", "-t", target).Run(); err != nil {
					logDebug("[resume] skipping pane %s — tmux window not found\n", pe.PaneID)
					continue
				}

				ttydPort, err := util.FindFreePort()
				if err != nil {
					return streamError(span, fmt.Errorf("failed to find free port: %w", err))
				}

				ttydCmd := exec.Command("ttyd",
					"--port", fmt.Sprintf("%d", ttydPort),
					"tmux", "attach", "-t", target,
				)
				if err := ttydCmd.Start(); err != nil {
					return streamError(span, fmt.Errorf("failed to start ttyd for pane %s: %w", pe.PaneID, err))
				}

				time.Sleep(500 * time.Millisecond)

				metaCh := make(chan []byte, 16)
				go broadcast.ConnectBroadcast(sessionID, status, metaCh, ttydPort, pe.PaneID)

				maybeStartChatChannel(sessionID, pe.PaneID, status)

				pane := &types.PaneInfo{
					PaneId:          pe.PaneID,
					Name:            pe.PaneID,
					TmuxWindow:      pe.PaneID,
					TtydPort:        ttydPort,
					TtydPID:         ttydCmd.Process.Pid,
					ClaudeSessionID: pe.ClaudeSessionID,
					MetaCh:          metaCh,
					Active:          true,
					Done:            make(chan struct{}),
				}
				if mainPane == nil {
					mainPane = pane
				}
			}
		} else {
			logDebug("[resume] tmux session %s not found — creating new session and resuming Claude\n", sessionName)

			cmd := exec.Command("tmux", "new-session", "-d", "-s", sessionName, "-n", "control")
			if err := cmd.Run(); err != nil {
				return streamError(span, fmt.Errorf("failed to create tmux session: %w", err))
			}

			exec.Command("tmux", "set-environment", "-t", sessionName, "VIBECAST_SESSION_ID", sessionID).Run()
			exec.Command("tmux", "set-environment", "-t", sessionName, "VIBECAST_BROADCAST_ID", sf.BroadcastID).Run()
			// Propagate OTEL env vars to the new tmux session
			for k, v := range serverEnv {
				exec.Command("tmux", "set-environment", "-t", sessionName, k, v).Run()
			}
			// Ensure vibecast.stream_id is in OTEL_RESOURCE_ATTRIBUTES
			{
				sessionAttr := "vibecast.stream_id=" + sessionID
				existing := os.Getenv("OTEL_RESOURCE_ATTRIBUTES")
				if v, ok := serverEnv["OTEL_RESOURCE_ATTRIBUTES"]; ok && existing == "" {
					existing = v
				}
				updated := sessionAttr
				if existing != "" {
					updated = existing + "," + sessionAttr
				}
				exec.Command("tmux", "set-environment", "-t", sessionName, "OTEL_RESOURCE_ATTRIBUTES", updated).Run()
			}
			exec.Command("tmux", "set-option", "-t", sessionName, "window-size", "largest").Run()
			exec.Command("tmux", "set-option", "-t", sessionName, "status", "on").Run()
			// Match the fresh-start streaming status bar.
			vibecastPathResume, _ := os.Executable()
			exec.Command("tmux", "set-option", "-t", sessionName, "status-style", "bg=default,fg=colour250").Run()
			exec.Command("tmux", "set-option", "-t", sessionName, "status-interval", "5").Run()
			exec.Command("tmux", "set-option", "-t", sessionName, "status-left", " #[fg=colour196,bold]●#[default,fg=colour208,bold] AGENTICS LIVE#[default,fg=colour250] ").Run()
			exec.Command("tmux", "set-option", "-t", sessionName, "status-left-length", "50").Run()
			exec.Command("tmux", "set-option", "-t", sessionName, "status-right",
				fmt.Sprintf(" #[fg=colour208,bold]#(%s viewers)#[default,fg=colour250] viewers  •  F10 stop  •  Ctrl-b d detach ", vibecastPathResume)).Run()
			exec.Command("tmux", "set-option", "-t", sessionName, "status-right-length", "80").Run()
			exec.Command("tmux", "set-option", "-t", sessionName, "status-justify", "centre").Run()

			// Bind F-keys at the tmux session level
			BindFKeys(sessionName)

			// Re-seed the agent config home before respawning: this fresh `--resume` process
			// has no CODEX_HOME set, so without this codex would relaunch against the un-seeded
			// real ~/.codex (no hooks, no MCP completion tools, possible folder-trust prompt).
			seedAgentConfig(sessionName)

			for _, pe := range paneEntries {
				pane, err := SpawnPane(sessionName, sessionID, pe.PaneID, pe.PaneID, status, pe.ClaudeSessionID)
				if err != nil {
					logDebug("[resume] failed to spawn pane %s: %v\n", pe.PaneID, err)
					continue
				}
				if mainPane == nil {
					mainPane = pane
				}
			}
		}

		if mainPane == nil {
			return streamError(span, fmt.Errorf("no valid panes found for session %s", sessionID))
		}

		if sf.Project != "" || sf.Workspace != "" {
			go func() {
				time.Sleep(2 * time.Second)
				payload := map[string]interface{}{
					"type":      "metadata",
					"subtype":   "stream_info",
					"owner":     sf.Owner,
					"project":   sf.Project,
					"workspace": sf.Workspace,
					"startedAt": sf.StartedAt,
				}
				if sp := readAppendSystemPrompt(); sp != "" {
					payload["systemPrompt"] = sp
				}
				streamInfo, _ := json.Marshal(payload)
				mainPane.MetaCh <- streamInfo
			}()
		}

		// Broadcast capabilities (keyboard enabled if PIN is configured)
		go func() {
			time.Sleep(3 * time.Second)
			caps := map[string]interface{}{
				"type":     "metadata",
				"subtype":  "capabilities",
				"keyboard": os.Getenv("VIBECAST_KEYBOARD_PIN") != "",
			}
			capsJson, _ := json.Marshal(caps)
			mainPane.MetaCh <- capsJson
		}()

		resumeBroadcastID := sf.BroadcastID
		if resumeBroadcastID == "" {
			resumeBroadcastID = sessionID
		}
		viewerURL := util.BuildViewerURL(serverHost, resumeBroadcastID)

		return types.StreamStartedMsg{
			SessionID:       sessionID,
			BroadcastID:     resumeBroadcastID,
			URL:             viewerURL,
			PID:             mainPane.TtydPID,
			TtydPort:        mainPane.TtydPort,
			MetaCh:          mainPane.MetaCh,
			ClaudeSessionID: mainPane.ClaudeSessionID,
			PinCode:         pinCode,
			MainPane:        mainPane,
		}
	}
}

// StopStream stops the broadcast and cleans up.
// Optional stopMessage and stopConclusion are passed to the server session-event endpoint.
func StopStream(pid int, sessionName, sessionID string, promptSharing bool, panes []types.PaneInfo, keepTmux bool, stopMessage ...string) tea.Cmd {
	return func() tea.Msg {
		_, span := telemetry.Tracer().Start(context.Background(), "vibecast.stream.stop",
			trace.WithAttributes(attribute.String("session.id", sessionID)))
		defer span.End()

		// Grace period: wait for final hooks (tool_use_end, assistant_response)
		// to flush their metadata before we disconnect
		grace := 10 * time.Second
		if util.EndsWithTurn() {
			// The stop hook asked for this after it had posted the answer, and someone may
			// be waiting to write the next message.
			grace = 2 * time.Second
		}
		fmt.Fprintf(os.Stderr, "[stop] Graceful shutdown: waiting %s for final metadata flush...\n", grace)
		time.Sleep(grace)

		{
			sf := session.FindActiveSession()
			host := ""
			if sf != nil {
				host = sf.ServerHost
			}
			if host == "" {
				host = util.GetServerHost()
			}
			apiURL := util.ServerURL(host, "/api/lives/session-event")
			eventData := map[string]interface{}{
				"sessionId": sessionID,
				"event":     "end",
			}
			// The next job needs this to go on with the conversation. The SessionStart hook
			// reports it too, but it runs before the broadcast is connected and can be refused.
			if own, err := session.ReadSessionFile(filepath.Join(session.SessionsDir(), sessionID+".json")); err == nil && own.ClaudeSessionID != "" {
				eventData["claudeSessionId"] = own.ClaudeSessionID
			}
			// Include message and conclusion if provided
			if len(stopMessage) > 0 && stopMessage[0] != "" {
				eventData["message"] = stopMessage[0]
			}
			if len(stopMessage) > 1 && stopMessage[1] != "" {
				eventData["conclusion"] = stopMessage[1]
			}
			if len(stopMessage) > 2 && stopMessage[2] != "" {
				eventData["gitCommit"] = stopMessage[2]
			}
			if len(stopMessage) > 3 && stopMessage[3] != "" {
				eventData["gitBranch"] = stopMessage[3]
			}
			if len(stopMessage) > 4 && stopMessage[4] != "" {
				eventData["gitPushError"] = stopMessage[4]
			}
			// Include jobId if set via env (runner scenario)
			if jobId := os.Getenv("AGENTICS_JOB_ID"); jobId != "" {
				eventData["jobId"] = jobId
			}
			eventBody, _ := json.Marshal(eventData)
			if resp, err := util.PostLivesJSON(apiURL, eventBody); err != nil {
				fmt.Fprintf(os.Stderr, "[stop] failed to post session-event end: %v\n", err)
			} else {
				resp.Body.Close()
			}
		}

		// Mark the span as error when conclusion is not success so failures
		// are visible as errors in the Aspire dashboard / distributed traces.
		conclusion := ""
		if len(stopMessage) > 1 {
			conclusion = stopMessage[1]
		}
		if conclusion != "" && conclusion != "success" {
			msg := conclusion
			if len(stopMessage) > 0 && stopMessage[0] != "" {
				msg = stopMessage[0]
			}
			span.SetStatus(codes.Error, msg)
			span.SetAttributes(
				attribute.String("station.conclusion", conclusion),
				attribute.String("station.completion_message", msg),
			)
		} else if conclusion == "success" && len(stopMessage) > 0 && stopMessage[0] != "" {
			span.SetAttributes(
				attribute.String("station.conclusion", "success"),
				attribute.String("station.completion_message", stopMessage[0]),
			)
		}

		session.DeleteSessionFile(sessionID)

		os.RemoveAll(hooks.TranscriptCursorDir(sessionID))

		for _, pane := range panes {
			if pane.TtydPID > 0 {
				if proc, err := os.FindProcess(pane.TtydPID); err == nil {
					proc.Kill()
				}
			}
		}

		if pid > 0 {
			proc, err := os.FindProcess(pid)
			if err == nil {
				proc.Kill()
			}
		}

		if !keepTmux {
			for _, pane := range panes {
				groupSess := sessionName + "-ttyd-" + pane.PaneId
				exec.Command("tmux", "kill-session", "-t", groupSess).Run()
			}
			exec.Command("tmux", "kill-session", "-t", sessionName).Run()
		}

		return types.StreamStoppedMsg{}
	}
}

// ApproveImage sends an image approval/rejection to the server.
func ApproveImage(sessionID, imageID string, approved bool) {
	sf := session.FindActiveSession()
	if sf == nil {
		return
	}
	url := util.ServerURL(sf.ServerHost, "/api/lives/image-approve")
	payload, _ := json.Marshal(map[string]interface{}{
		"sessionId": sessionID,
		"imageId":   imageID,
		"approved":  approved,
	})
	req, err := http.NewRequest("POST", url, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	util.ApplyAgenticsToken(req)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	resp.Body.Close()
}
