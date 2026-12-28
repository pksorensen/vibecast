package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pksorensen/vibecast/internal/util"
)

// codexAdapter builds the launch/resume commands for OpenAI Codex CLI (0.142.x). It is the
// second agent behind the internal/agent seam; the conformance suite
// (VIBECAST_CONFORMANCE_AGENTS=codex) is its spec. codex_test.go pins the exact command
// strings.
//
// Three deliberate differences from the Claude adapter, all grounded in
// docs/agents/research/codex.md:
//   - No `--dangerously-skip-permissions`. The enforcement floor is approval_policy=on-request
//     + the PreToolUse guard hook. Codex additionally runs with -s danger-full-access
//     (sandbox_mode ONLY — see codexSandboxFlag), because its default workspace-write OS
//     sandbox cannot initialize in the ALP Runner container. vibecast must STILL never pass
//     `--dangerously-bypass-approvals-and-sandbox` — that flag ALSO kills approvals, and a
//     golden-test invariant forbids it.
//   - No session-id pre-assignment. Codex generates its own UUIDv7 and surfaces it via the
//     SessionStart hook (discover-identity), so a fresh launch carries no session-id flag
//     even when spec.AgentSessionID is set.
//   - Resume is `codex resume <uuid>` (a thread id), falling back to `codex resume --last`
//     when no valid id is known — not claude's `--resume/--continue`.
//
// Every launch carries --dangerously-bypass-hook-trust: vibecast writes a hooks.json into
// the codex config layer (see CodexHooksJSON) to wire the SessionStart discover-identity
// hook + PreToolUse guard, and codex would otherwise block on an interactive "hooks need
// review" gate. This flag is hook-trust ONLY — a separate axis from the sandbox posture
// (which -s danger-full-access sets) and from approvals (which stay on-request). The
// forbidden --dangerously-bypass-approvals-and-sandbox collapses all three at once; vibecast
// never passes it. --dangerously-bypass-hook-trust is both a global option and a `resume`
// subcommand option, and hooks.json persists in CODEX_HOME across a resume, so both launch
// paths carry it.
//
// v1 covers the launch surface: model + station system-prompt append
// (developer_instructions) + initial prompt + resume + hook wiring. Effort and guard-tuning
// land in later conformance-driven increments.
type codexAdapter struct{}

// codexHookTrustFlag skips codex's interactive hooks-review gate so vibecast's generated
// hooks.json loads non-interactively. Hook-trust only — NOT the sandbox/approval bypass.
const codexHookTrustFlag = " --dangerously-bypass-hook-trust"

// codexSandboxFlag runs codex with sandbox_mode=danger-full-access (the `-s`/`--sandbox`
// flag ONLY — never --dangerously-bypass-approvals-and-sandbox, which additionally sets
// approval=never and is forbidden by a golden-test invariant).
//
// Why this is deliberate, not a weakening: codex enforces its default workspace-write sandbox
// by wrapping every model-generated write/shell command in its bundled codex-linux-sandbox,
// which requires an unprivileged user namespace + a uid_map write. The ALP Runner container
// (and this devcontainer) denies that write — `unshare -Ur true` fails with
// `write failed /proc/self/uid_map: Operation not permitted`. Under workspace-write that makes
// EVERY apply_patch/write fail inside the sandbox; codex then stalls on an unanswerable
// "retry without sandbox?" prompt (conformance C05 timed out this way). No codex config fixes
// it (network_access=true doesn't help — the block is the userns, not the netns).
//
// danger-full-access removes only that OS backstop. It is NOT the approval bypass:
// approval_policy stays on-request, and — verified empirically — vibecast's PreToolUse guard
// hook STILL FIRES under danger-full-access, so the semantic dangerous-command block (C08)
// remains the enforcement floor. The container itself is the isolation boundary; the OS
// sandbox beneath the guard hook was redundant here and could not initialize regardless.
// Operator-signed-off: "we trust LLMs to run in this environment." Set on both launch and
// resume (-s is valid on the resume subcommand too). See docs/agents/research/codex.md.
const codexSandboxFlag = " -s danger-full-access"

// codexMCPToolExposureFlags forces vibecast's MCP tools to be exposed directly in the model's
// toolset instead of being hidden behind codex's tool_search meta-tool.
//
// Codex 0.142.x ships two enabled features — tool_search_always_defer_mcp_tools and
// tool_suggest — that DEFER MCP-server tools: the tools are loaded and reachable, but the
// model sees only a `tool_search.tool_search_tool` and must "search" to surface them. gpt-5.5
// searches unreliably, so vibecast's completion-signal tools (stop_broadcast — the C07 path)
// were invoked only sometimes, and the model would report "the tool is not available in this
// session." Disabling BOTH features (neither alone suffices) puts vibecast/<tool> back in the
// direct toolset. -c dotted overrides are used (not a config.toml [features] table) so they
// compose cleanly with any real user config, which may already carry a [features] section.
//
// Trade-off: this opts vibecast-launched codex out of the large-toolset context optimization.
// For vibecast's ~10 MCP tools plus codex builtins that is negligible and buys deterministic
// tool-calling, which the Operator contract requires. See docs/agents/research/codex.md and
// the C07 conformance scenario.
const codexMCPToolExposureFlags = " -c features.tool_suggest=false -c features.tool_search_always_defer_mcp_tools=false"

// codexPluginDisableFlag turns off codex's plugin feature for vibecast-launched sessions
// (`-c features.plugins=false`, the dotted-override equivalent of `--disable plugins`).
//
// On startup in a fresh CODEX_HOME — which every vibecast-managed session gets — codex stages
// its plugin marketplace into `$CODEX_HOME/.tmp/plugins-clone-XXXX/` via a detached git clone.
// For an unattended ALP Operator that is pure downside: a per-launch network dependency + latency
// + failure surface + uncontrolled third-party code, none of which the station wants (vibecast
// controls the station via its system prompt, MCP tools, and hooks — not the user's plugins).
//
// It also removed a real conformance flake: the background clone kept writing under the test's
// t.TempDir() after the scenario ended, so Go's auto-RemoveAll raced it and failed the test with
// "directory not empty" (observed on C05/C09-adjacent C03 runs). Disabling the feature means the
// `.tmp` staging dir is never created (verified: `.tmp` present with plugins on, absent with it
// off), so cleanup is deterministic. Same `-c features.*` idiom as codexMCPToolExposureFlags, so
// it composes with any real user [features] table.
const codexPluginDisableFlag = " -c features.plugins=false"

// codexJobModeInstructions is a developer-instructions preamble carried by every
// vibecast-launched codex running in job mode (AGENTICS_JOB_MODE=1 → LaunchSpec.JobMode). It
// bridges codex's tool model to vibecast's Operator completion contract: the job is done only
// when the agent calls the stop_broadcast MCP tool with a conclusion.
//
// Empirically load-bearing (conformance C07). With the vibecast MCP server registered and its
// tools exposed directly (codexMCPToolExposureFlags), a bare "call stop_broadcast now" user
// prompt still made gpt-5.5 call the tool 0/5 times — it silently finished, and sometimes
// reported the tool "is not available." Prepending this mandate to developer_instructions made
// it 5/5. The tool_search language is a defensive fallback: if a codex version/flag-state does
// defer the tool behind the tool_search meta-tool, this tells the model to load it first
// rather than declaring it unavailable.
//
// Job-mode-gated on purpose: mandating stop_broadcast in an interactive broadcast would end
// the stream after the first task. Kept ASCII-only (no quote/$/backslash/backtick/!) so it
// rides safely inside BOTH the single-quoted and double-quoted shell forms below.
const codexJobModeInstructions = "VIBECAST JOB MODE. This is an unattended broadcast job. Your broadcast lifecycle tools (stop_broadcast, get_broadcast_status, and related controls) are provided by the vibecast MCP server. Codex may defer MCP-server tools behind the tool_search tool rather than listing them directly; if a tool such as stop_broadcast is not in your visible tool list, call tool_search to load it first, then call it. When the job is complete, your final action MUST be to call stop_broadcast with a conclusion (for example conclusion=success) and a one-line summary message. Never end the session, and never report that stop_broadcast is unavailable, without first calling it or using tool_search to load it."

func (codexAdapter) Kind() Kind                  { return KindCodex }
func (codexAdapter) BinaryName() string          { return "codex" }
func (codexAdapter) DiscoversOwnSessionID() bool { return true }

func (codexAdapter) BuildCommand(binPath string, spec LaunchSpec) (string, error) {
	cmd := binPath + codexHookTrustFlag + codexMCPToolExposureFlags + codexPluginDisableFlag + codexSandboxFlag
	cmd += codexModelFlag(spec.Model, spec.ModelTier) + codexEffortFlag(spec.Effort)
	cmd += codexDeveloperInstructionsFlag(spec.SystemPromptFile, spec.SystemPromptInline, spec.JobMode && !spec.EndWithTurn)
	cmd += codexInitialPromptArg(spec.InitialPromptFile)
	return cmd, nil
}

func (codexAdapter) BuildResumeCommand(binPath string, spec LaunchSpec, agentSessionID string) (string, error) {
	if spec.JobMode && agentSessionID != "" && !util.IsUUID(agentSessionID) {
		return "", unusableResumeID(KindCodex, agentSessionID)
	}
	// Without its flags a resumed conversation would go on with codex's default model.
	devInstr := codexModelFlag(spec.Model, spec.ModelTier) + codexEffortFlag(spec.Effort) +
		codexDeveloperInstructionsFlag(spec.SystemPromptFile, spec.SystemPromptInline, spec.JobMode && !spec.EndWithTurn)
	initialPrompt := codexInitialPromptArg(spec.InitialPromptFile)
	if agentSessionID != "" && util.IsUUID(agentSessionID) {
		return binPath + " resume" + codexHookTrustFlag + codexMCPToolExposureFlags + codexPluginDisableFlag + codexSandboxFlag + devInstr + " " + agentSessionID + initialPrompt, nil
	}
	if agentSessionID != "" {
		logDebug("[codex-cmd] dropping resume %q: not a UUID, falling back to --last\n", agentSessionID)
	}
	return binPath + " resume" + codexHookTrustFlag + codexMCPToolExposureFlags + codexPluginDisableFlag + codexSandboxFlag + devInstr + " --last" + initialPrompt, nil
}

// codexHomeIsVibecastSeeded reports whether dir already carries vibecast's MCP wiring
// (a config.toml with the [mcp_servers.vibecast] table). True means the config home was
// already provisioned by vibecast — either the conformance harness's host-side seed
// (prepareCodexConfig) or a prior Prepare in this same process (restart). Prepare then reuses
// it verbatim instead of re-seeding, which (a) makes Prepare idempotent and (b) keeps the
// 33/33-green conformance harness unperturbed: the harness always points CODEX_HOME at a dir
// it has already seeded, so Prepare detects it and no-ops rather than building a second home.
func codexHomeIsVibecastSeeded(dir string) bool {
	if dir == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if err != nil {
		return false
	}
	return strings.Contains(string(data), "[mcp_servers.vibecast]")
}

// Prepare seeds an isolated CODEX_HOME so a vibecast-launched codex fires the vibecast
// lifecycle hooks (SessionStart discover-identity, PreToolUse guard, …), can call the vibecast
// MCP tools (stop_broadcast — the C07 completion path), and trusts the work dir without a
// folder-trust prompt. It is the production analog of the conformance harness's host-side
// prepareCodexConfig; both share the CodexHooksJSON / CodexMCPServersTOML generators.
//
// The real codex config dir is CODEX_HOME (else ~/.codex). If that already carries vibecast's
// MCP wiring (codexHomeIsVibecastSeeded) — the harness pre-seeds it, and a same-process restart
// re-enters here — Prepare returns it unchanged (no re-copy, no double trust/MCP append).
// Otherwise it builds a fresh isolated home under in.BaseDir: copies auth.json + config.toml
// verbatim from the real dir (so codex stays logged in and inherits the operator's
// model_providers), appends a workspace trust entry + the vibecast MCP server (forwarding
// VIBECAST_HOME, which codex's sanitized MCP subprocess env would otherwise drop — every tool
// call fails with "control server unavailable" without it), then writes hooks.json. Real user
// files are only read, never written.
func (codexAdapter) Prepare(in PrepareInput) (map[string]string, error) {
	realDir := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if realDir == "" {
		realDir = filepath.Join(os.Getenv("HOME"), ".codex")
	}
	if codexHomeIsVibecastSeeded(realDir) {
		return map[string]string{"CODEX_HOME": realDir}, nil
	}

	// Codex keeps its conversations inside its home, so a home under the per-job BaseDir loses
	// them when the job ends. Config, login and hooks are still written anew for every job.
	cfgDir := filepath.Join(in.BaseDir, "codex-home")
	if in.StateDir != "" {
		kept := filepath.Join(in.StateDir, "codex-home")
		if err := os.MkdirAll(kept, 0o700); err != nil {
			logDebug("[codex] state dir %s unusable, this conversation will not outlive the job: %v\n", kept, err)
		} else {
			cfgDir = kept
		}
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		return nil, err
	}

	// auth.json (0600) so `codex login status` stays green against the same account. Absence is
	// tolerated — env-key / model-provider auth may cover it.
	if auth, err := os.ReadFile(filepath.Join(realDir, "auth.json")); err == nil {
		if err := os.WriteFile(filepath.Join(cfgDir, "auth.json"), auth, 0o600); err != nil {
			return nil, err
		}
	} else if err := os.Remove(filepath.Join(cfgDir, "auth.json")); err != nil && !os.IsNotExist(err) {
		// A kept home must not go on using a login the operator has since removed.
		return nil, err
	}

	// config.toml verbatim (inherits model_providers + onboarding), then a trust entry for the
	// work dir and the vibecast MCP server. A distinct [projects."path"] sub-table is required —
	// a bare dotted key at EOF would inherit the previous table's context (e.g. land under
	// [model_providers.x]).
	var toml strings.Builder
	base, baseErr := os.ReadFile(filepath.Join(realDir, "config.toml"))
	// With VIBECAST_CODEX_BASE_URL (the runner sets it for Foundry and other
	// OpenAI-compatible endpoints) and no provider of the operator's own, select
	// an env-key provider. The top-level key must precede every table.
	providerURL := strings.TrimSpace(os.Getenv("VIBECAST_CODEX_BASE_URL"))
	addProvider := providerURL != "" && !codexConfigSelectsProvider(string(base))
	if addProvider {
		toml.WriteString("model_provider = \"" + CodexEnvProviderName + "\"\n")
	}
	if baseErr == nil {
		toml.Write(base)
		if !strings.HasSuffix(toml.String(), "\n") {
			toml.WriteByte('\n')
		}
	}
	if addProvider {
		toml.WriteString(CodexProviderTOML(providerURL))
	}
	if in.Workspace != "" {
		trustPaths := map[string]bool{in.Workspace: true}
		if rp, err := filepath.EvalSymlinks(in.Workspace); err == nil {
			trustPaths[rp] = true
		}
		for p := range trustPaths {
			esc := strings.ReplaceAll(p, `\`, `\\`)
			esc = strings.ReplaceAll(esc, `"`, `\"`)
			fmt.Fprintf(&toml, "\n[projects.\"%s\"]\ntrust_level = \"trusted\"\n", esc)
		}
	}
	if in.VibecastBin != "" {
		mcpEnv := map[string]string{}
		if in.VibecastHome != "" {
			mcpEnv["VIBECAST_HOME"] = in.VibecastHome
		}
		toml.WriteString(CodexMCPServersTOML(in.VibecastBin, mcpEnv))
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(toml.String()), 0o600); err != nil {
		return nil, err
	}

	// hooks.json — codex loads it from the config layer regardless of workspace trust; the
	// absolute vibecast path is baked in (CodexHooksJSON) so the hook subprocess resolves
	// without PATH assumptions. --dangerously-bypass-hook-trust (codexHookTrustFlag) loads it
	// without the interactive review gate.
	if in.VibecastBin != "" {
		if err := os.WriteFile(filepath.Join(cfgDir, "hooks.json"), CodexHooksJSON(in.VibecastBin), 0o600); err != nil {
			return nil, err
		}
	}

	return map[string]string{"CODEX_HOME": cfgDir}, nil
}

// codexModelFlag maps the per-station model config to `codex -m <model>`. Codex model names
// are freeform strings (no fixed tier aliases like Claude's opus/sonnet/haiku), so a
// specific model wins, and an otherwise-unmapped tier is passed through as the model name
// for codex to validate. Empty → no flag (codex default).
func codexModelFlag(model, tier string) string {
	model, tier = dropClaudeModel(model), dropClaudeModel(tier)
	if m := strings.TrimSpace(model); m != "" {
		return " -m '" + strings.ReplaceAll(m, "'", "'\"'\"'") + "'"
	}
	if t := strings.TrimSpace(tier); t != "" {
		return " -m '" + strings.ReplaceAll(t, "'", "'\"'\"'") + "'"
	}
	return ""
}

// dropClaudeModel empties a claude model name. A line or project default is written for claude,
// and codex would stop at launch on a model its provider does not have.
func dropClaudeModel(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if claudeValidModelTiers[n] || n == "fable" || strings.HasPrefix(n, "claude-") {
		logDebug("[codex-cmd] dropping model %q: it is a claude model\n", name)
		return ""
	}
	return name
}

var codexEfforts = map[string]bool{"none": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true}

// codexEffortFlag maps the effort to codex's config key. A level codex does not know is dropped.
func codexEffortFlag(effort string) string {
	e := strings.ToLower(strings.TrimSpace(effort))
	if e == "" {
		return ""
	}
	if !codexEfforts[e] {
		logDebug("[codex-cmd] dropping effort %q: codex does not have it\n", effort)
		return ""
	}
	return " -c model_reasoning_effort=" + e
}

// codexDeveloperInstructionsFlag maps the station's appended system prompt to codex's
// `-c developer_instructions=<value>` override. Verified with `codex debug prompt-input`:
// the value lands in a developer-role message that APPENDS to codex's base instructions
// (never replaces them — that would be model_instructions_file, deliberately avoided).
//
// Codex parses the `-c` value as TOML and falls back to the raw string literal when the
// parse fails (per `codex -c --help`), so multi-line station prose with embedded quotes,
// newlines, backslashes, and even a leading `[section]` rides through `"$(cat 'file')"`
// verbatim — probed empirically. This is the same file-first, shell-reads-at-exec shape as
// claudeAppendSystemPromptFlag; no Go-side escaping is needed. (Edge case: a prompt that is
// itself a single valid TOML token — e.g. exactly `true` or `"x"` — would be TOML-coerced;
// real station prompts are always multi-word prose and never are.)
//
// In job mode (jobMode) the codexJobModeInstructions mandate is PREPENDED to whatever station
// prompt is present. Both ride in the single -c developer_instructions override — a second -c
// developer_instructions would clobber (last dotted override wins), not merge — so the mandate
// and the station prose are concatenated into one value, separated by a blank line. The
// mandate is ASCII-only, so it is literal inside both the double-quoted (file) and
// single-quoted (inline/mandate-only) shell forms.
func codexDeveloperInstructionsFlag(file, inline string, jobMode bool) string {
	preamble := ""
	if jobMode {
		preamble = codexJobModeInstructions
	}
	// Prefer file-based (avoids shell quoting issues with special chars/JSON), matching claude.
	if file != "" {
		escapedPath := strings.ReplaceAll(file, "'", "'\"'\"'")
		if preamble != "" {
			return " -c developer_instructions=\"" + preamble + "\n\n$(cat '" + escapedPath + "')\""
		}
		return " -c developer_instructions=\"$(cat '" + escapedPath + "')\""
	}
	if inline != "" {
		escaped := strings.ReplaceAll(inline, "'", "'\"'\"'")
		if preamble != "" {
			return " -c developer_instructions='" + preamble + "\n\n" + escaped + "'"
		}
		return " -c developer_instructions='" + escaped + "'"
	}
	if preamble != "" {
		return " -c developer_instructions='" + preamble + "'"
	}
	return ""
}

// codexInitialPromptArg passes the initial job prompt as a positional argument, read from
// the file so multi-line content survives without shell-escaping or send-keys timing. The
// positional prompt auto-submits in the codex TUI. A missing or empty file DROPS the
// argument (codex would otherwise sit idle at the composer). Mirrors claudeInitialPromptArg.
func codexInitialPromptArg(file string) string {
	if file == "" {
		return ""
	}
	info, err := os.Stat(file)
	if err != nil || info.Size() == 0 {
		logDebug("[codex-cmd] VIBECAST_INITIAL_PROMPT_FILE=%s missing or empty (err=%v) — dropping prompt arg\n", file, err)
		return ""
	}
	escapedPath := strings.ReplaceAll(file, "'", "'\"'\"'")
	// "--" because a prompt may itself begin with a dash.
	return " -- \"$(cat '" + escapedPath + "')\""
}

// codexHookEntry builds one hooks.json matcher block wiring a codex lifecycle event to
// `<bin> hook <sub>`. Codex shell-splits the command string (verified against 0.142.x), so
// the claude-style single-string form with args works unchanged.
func codexHookEntry(bin, sub string) map[string]any {
	return map[string]any{
		"hooks": []map[string]any{
			{"type": "command", "command": bin + " hook " + sub},
		},
	}
}

// CodexHooksJSON returns the hooks.json that wires codex's lifecycle events to the vibecast
// hook subcommands. Codex uses the same hooks.json schema as Claude Code (event → array of
// matcher blocks, each with a `hooks` list of `{type:"command", command}`), so this mirrors
// claude-plugin/hooks/hooks.json but with the vibecast binary path baked absolute — codex
// has no ${CLAUDE_PLUGIN_ROOT}-style expansion guarantee.
//
// The launch path writes this into the codex config layer ($CODEX_HOME/hooks.json) and
// launches with --dangerously-bypass-hook-trust (see codexHookTrustFlag) so the hooks load
// without the interactive review gate. SessionStart carries the discover-identity flow (the
// hook reports codex's self-generated UUIDv7, which vibecast records into the session file);
// PreToolUse carries both the process-kill guard and the tool-metadata emitter.
func CodexHooksJSON(vibecastBin string) []byte {
	hooks := map[string]any{
		"SessionStart":     []any{codexHookEntry(vibecastBin, "session")},
		"UserPromptSubmit": []any{codexHookEntry(vibecastBin, "prompt")},
		"PreToolUse": []any{
			codexHookEntry(vibecastBin, "guard"),
			codexHookEntry(vibecastBin, "tool"),
		},
		"PostToolUse": []any{codexHookEntry(vibecastBin, "post-tool")},
		"Stop":        []any{codexHookEntry(vibecastBin, "stop")},
	}
	out, _ := json.MarshalIndent(map[string]any{"hooks": hooks}, "", "  ")
	return out
}

// CodexMCPServersTOML returns the config.toml fragment that registers the vibecast MCP
// server (`<bin> mcp serve`) with codex, to be appended to CODEX_HOME/config.toml.
//
// Two codex-specific differences from claude's plugin .mcp.json, both verified empirically
// against codex-cli 0.142.5, both load-bearing:
//
//  1. Explicit env forwarding. Claude inherits the pane's environment for its plugin MCP
//     server, so it resolves the control socket from VIBECAST_HOME with no extra wiring.
//     Codex sanitizes the MCP subprocess environment down to ~9 base vars (PATH, HOME, PWD,
//     …), dropping every VIBECAST_* the pane exported — confirmed with an env-dumping probe
//     server. So the env the server needs (at minimum VIBECAST_HOME, which resolves
//     $VIBECAST_HOME/.vibecast/control.sock) MUST be re-declared in this `env` table; codex
//     forwards exactly the keys listed here and nothing else. Omit it and every tool call
//     fails with "control server unavailable".
//
//  2. default_tools_approval_mode = "approve". In the interactive TUI, codex gates EVERY MCP
//     tool call behind an "Allow the vibecast MCP server to run tool …" dialog. vibecast runs
//     unattended (job mode), so an unanswered dialog stalls the whole session. Claude's
//     --dangerously-skip-permissions auto-approves all its tools; this is the codex analog,
//     scoped to vibecast's OWN control-plane MCP tools (stop_broadcast, restart_claude, …) —
//     the agent signalling lifecycle back to vibecast, not doing work in the workspace. It is
//     NOT the approval bypass: the agent's shell + apply_patch calls stay gated by
//     approval=on-request + the PreToolUse guard hook. (The OS sandbox is disabled via
//     -s danger-full-access because it can't initialize in the runner container — see
//     codexSandboxFlag — so the guard hook, not the OS sandbox, is the enforcement floor.)
//     --dangerously-bypass-approvals-and-sandbox would remove approvals AND the guard-gated
//     approval path too; this never touches either.
//
//  3. tool_timeout_sec. The ask_question tool blocks until the question is answered
//     (VIBECAST_ASK_TIMEOUT, default 30 minutes); codex's default per-call MCP timeout is
//     60 seconds, so it is raised to the ask timeout plus a minute of slack.
//
//  4. env_vars = ["AGENTICS_TOKEN"], only when AGENTICS_TOKEN is set: forwards the runner
//     bearer from codex's own environment by name (verified against codex-cli 0.167.0, which
//     parses and validates both env_vars and tool_timeout_sec), so the secret is not written
//     into config.toml.
//
// env keys are emitted sorted for deterministic output (golden-test stable). An empty env
// map omits the `env` line entirely.
// CodexEnvProviderName is the model provider vibecast adds when VIBECAST_CODEX_BASE_URL is set.
const CodexEnvProviderName = "vibecast-env"

// codexConfigSelectsProvider reports whether a config.toml already chooses a
// model provider with a top-level `model_provider = …` (before any table).
func codexConfigSelectsProvider(cfg string) bool {
	for _, line := range strings.Split(cfg, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			return false
		}
		if k, _, ok := strings.Cut(t, "="); ok && strings.TrimSpace(k) == "model_provider" {
			return true
		}
	}
	return false
}

// CodexProviderTOML is an OpenAI Responses provider at baseURL whose key codex
// reads from OPENAI_API_KEY (forwarded into the tmux env by stream).
func CodexProviderTOML(baseURL string) string {
	esc := strings.ReplaceAll(strings.ReplaceAll(strings.TrimRight(baseURL, "/"), `\`, `\\`), `"`, `\"`)
	return "\n[model_providers." + CodexEnvProviderName + "]\n" +
		"name = \"vibecast (VIBECAST_CODEX_BASE_URL)\"\n" +
		"base_url = \"" + esc + "\"\n" +
		"env_key = \"OPENAI_API_KEY\"\n" +
		"wire_api = \"responses\"\n"
}

// CodexMCPForwardedEnv are the env names passed by name into codex's vibecast MCP
// subprocess (codex gives MCP servers a sanitized environment).
var CodexMCPForwardedEnv = []string{
	"AGENTICS_TOKEN",
	"AGENTICS_AUTO_GIT",
	"AGENTICS_COMMIT_MESSAGE_HINT",
	"AGENTICS_COMMIT_BACK_URL",
	"AGENTICS_COMMIT_BACK_CREDENTIAL_KIND",
	"AGENTICS_COMMIT_BACK_TOKEN",
	"AGENTICS_REPO_TOKEN",
}

func CodexMCPServersTOML(vibecastBin string, env map[string]string) string {
	var b strings.Builder
	b.WriteString("\n[mcp_servers.vibecast]\n")
	fmt.Fprintf(&b, "command = %s\n", tomlBasicString(vibecastBin))
	b.WriteString("args = [\"mcp\", \"serve\"]\n")
	// The MCP subprocess derives its ask_question control-socket wait from
	// VIBECAST_ASK_TIMEOUT, and codex strips its environment: forward it (only when set) so
	// that wait agrees with tool_timeout_sec below and the control server's wait, both of
	// which are computed in this process.
	if v := strings.TrimSpace(os.Getenv("VIBECAST_ASK_TIMEOUT")); v != "" {
		if _, ok := env["VIBECAST_ASK_TIMEOUT"]; !ok {
			withTimeout := make(map[string]string, len(env)+1)
			for k, val := range env {
				withTimeout[k] = val
			}
			withTimeout["VIBECAST_ASK_TIMEOUT"] = v
			env = withTimeout
		}
	}
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s = %s", k, tomlBasicString(env[k])))
		}
		fmt.Fprintf(&b, "env = { %s }\n", strings.Join(parts, ", "))
	}
	// Secrets and job switches are forwarded by name (env_vars) so their values never land
	// in config.toml; codex strips everything else from the MCP subprocess. The runner
	// bearer carries /api/lives uploads; the AGENTICS_AUTO_GIT family drives
	// stop_broadcast's uncommitted-changes refusal and commit-back push — without them
	// auto-git is silently a no-op under codex. Only names that are set are listed.
	var forward []string
	for _, k := range CodexMCPForwardedEnv {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			forward = append(forward, tomlBasicString(k))
		}
	}
	if len(forward) > 0 {
		fmt.Fprintf(&b, "env_vars = [%s]\n", strings.Join(forward, ", "))
	}
	// Auto-approve vibecast's own control tools (never the workspace sandbox — see doc above).
	b.WriteString("default_tools_approval_mode = \"approve\"\n")
	// ask_question holds its call open until a human answers; codex's default MCP tool
	// timeout (60s) would cut it off long before that.
	fmt.Fprintf(&b, "tool_timeout_sec = %d\n", codexMCPToolTimeoutSec())
	return b.String()
}

// codexMCPToolTimeoutSec is the per-call MCP timeout written for the vibecast server: the
// ask_question wait plus 60s, so the control-socket call times out (with a readable
// result) before codex abandons the tool call.
func codexMCPToolTimeoutSec() int {
	return int(util.AskQuestionTimeout().Seconds()) + 60
}

// tomlBasicString wraps s as a TOML basic string, escaping backslash and double-quote (the
// only two characters that can break out of a quoted value for the filesystem paths and env
// values we emit). Mirrors the quoted-key escaping used for project trust entries.
func tomlBasicString(s string) string {
	esc := strings.ReplaceAll(s, `\`, `\\`)
	esc = strings.ReplaceAll(esc, `"`, `\"`)
	return `"` + esc + `"`
}
