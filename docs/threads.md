# Threads

`vibecast thread` keeps a long-lived conversation with an agent running on behalf of a runner. It
is separate from broadcasts and jobs: no lobby, no ttyd, no stream, no job hooks.

| Command | Purpose |
| --- | --- |
| `vibecast thread run --spec FILE` | The worker for one wake. Ends when the thread sleeps |
| `vibecast thread list --state DIR [--json]` | Living workers, and agents that have lost theirs |
| `vibecast thread attach ID [--state DIR]` | Open the running terminal. Messages from the web wait until you leave (Ctrl-b d) |
| `vibecast thread release ID [--state DIR]` | End the agent and print the command to carry on without vibecast |
| `vibecast agents probe [--json]` | Installed agents that can run threads, with version and sign-in state |

`thread hook` and `thread exec` are called by vibecast itself.

## The specification

A JSON file with mode 0600: `server`, `token`, `threadId`, `generation`, `folder`, `agentKind`,
`agentSessionId` (absent the first time), `model`, `effort`, `permissionPolicy` (`ask` or `auto`),
`stateDir` and `policyFile`.

`policyFile` is the runner's own policy. While it says `"remote": false`, or cannot be read, the
worker takes in no messages, answers or commands. They stay on the platform.

## Exit codes

| Code | Meaning | What the runner does |
| --- | --- | --- |
| 0 | Slept, or a person ended the agent | Nothing |
| 1 | Other: agent or tmux missing, start-up dialog, state folder unusable | See the log |
| 10 | The agent crashed | |
| 11 | Sign-in required | |
| 12 | The conversation does not exist. It is never replaced by another | |
| 13 | Another process has the conversation open | |
| 14 | A newer wake has taken over | |
| 129, 130, 143 | The worker got a signal. **The agent still runs** | Start it again with the same specification |

## Files

Everything is under `<stateDir>/<threadId>/`, never in the repository. The folder may not be in
memory (tmpfs).

- `gen-N/` is one wake. `journal.jsonl` has the worker's state and its events, one line per step,
  on disk before anything is typed or sent. `hooks.jsonl` is what the agent's hooks reported.
  `agent.json` and `exit.json` say which process the agent is and how it ended. `token` exists
  until the server has all events of the wake.
- `requests/` has permissions and questions, their answers and how they ended.
- `sessions.json` lists the thread's conversations, `tmux` is its own tmux socket and `files/` has
  messages too long for the terminal.

## Rules worth knowing before changing something

- **Written down, then typed.** A message is `typing` in the journal before the first key. A worker
  that finds it so after a restart never types it again; it looks for proof, and otherwise says
  `uncertain`.
- **Accepted means that the message is in the agent's own conversation file.** For claude that is a
  `user` row or a `queued_command` attachment. A `queue-operation`, `last-prompt` or
  `api-request-blob` row holds the same text and proves nothing.
- **Hooks only write to disk.** A hook for a permission or a question then waits for an answer
  file. If the time runs out it prints nothing, which leaves the agent's own dialog open.
- Which agent runs is known in `internal/agent` only. `internal/thread` talks to the `ThreadAdapter`
  and `Session` interfaces.

## Tests

`go test ./internal/agent ./internal/thread` uses `tools/fake-agent`, a small terminal program, and
a fake server. It needs tmux and a disk folder (`VIBECAST_TEST_DIR`, default the user cache folder).
`VIBECAST_TEST_BIN` names a folder with `vibecast` and `vibecast-fake-agent` already built, which
saves time when running a few tests again. With `VIBECAST_TEST_CLAUDE=/a/folder/claude/trusts` the tests named `TestClaude…` in
`internal/thread` also run the real claude with haiku; `VIBECAST_TEST_LONG=1` adds the one that waits
eight minutes for an answer.

`VIBECAST_THREAD_IDLE`, `_REQUEST_WAIT`, `_LEASE`, `_READY`, `_SUBMIT`, `_FLUSH` and `_REFUSED`
shorten the waits for tests, as Go durations.
