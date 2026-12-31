# ACP

`vibecast acp` lets any client of the [Agent Client Protocol](https://agentclientprotocol.com) talk
to an agent that runs in its real terminal. The client gets structured messages; a person can open
the same terminal at any time and type in it. Vibecast is the adapter: it uses no other ACP adapter,
no agent SDK and no headless mode.

> Protocol version 2 only. The automatic tests use the fake agent. On 2026-12-31 it was also tried by
> hand with claude 2.1.358: permissions, questions with and without a form, cancel, a turn typed in the
> terminal, a queued prompt, a client killed while a permission was open, replay with the same ids
> and a retried prompt. The same day the same list, without the questions, was tried with codex 0.170.0,
> and also a refused edit, a command left in the background, a subagent and `/new`.

| Command | Purpose |
| --- | --- |
| `vibecast acp [--agent claude\|codex\|fake] [--keep 30m]` | Speak ACP on stdin and stdout until the client leaves |
| `vibecast acp list [--json]` | The sessions, with folder, title and whether the agent runs |
| `vibecast acp attach SESSION` | Open the terminal of a session. Leave it with Ctrl-b d |

One process serves one client and any number of sessions. Only protocol messages go to stdout; the
log goes to stderr.

## Layers

| Package | Knows about |
| --- | --- |
| `internal/agent` | How each agent is started, typed to and read. The only place that knows agents |
| `internal/thread` | `Host`: tmux, processes and locks, shared by `vibecast thread` and ACP |
| `internal/acp` | Sessions, prompts and receipts (`session.go`, `model.go`, `hub.go`), which know no protocol version. JSON-RPC (`rpc.go`). Version 2 of the protocol (`v2.go`) |

The core tells its front two separate things: "this prompt is in the conversation" and "the work has
ended". A prompt is answered on the first; the second is a `state_update`. Keep protocol names and
error codes out of the core. Version 2 is the only one we speak, and version 1 will not be added.

## The same messages from an assembly line job

A job runs the agent through its hooks and not through `vibecast acp`. The hooks put the same objects in
the `updates` field of what they post to `/api/lives/metadata` (`internal/acp/updates.go`): what
`session/update` has in `update`, for `user_message`, `agent_message` and `tool_call_update`.

- `_meta["dk.agentics/at"]` is when it happened. Hooks run side by side, so calls arrive in any order.
- An object with a known `messageId` or `toolCallId` fills in the one before it. A tool that has ended stays ended.
- The field is only sent to a server that has answered `"takesUpdates": true` to an earlier post in the same
  session. An older server would pass it on to viewers without hiding secrets.
- A title is not cut to size, so the receiver can find the secrets in it before it cuts.
- `updates` is missing when there is nothing to tell.

## Sessions

- With claude the ACP `sessionId` is the agent's own conversation id. Codex chooses the id itself, and tells
  it only with the first message (`agent.NamesItself`). The `sessionId` is then ours, and `session.json` has
  the agent's id once it is known. If vibecast is killed before it saved that id, the next one finds it in
  the hook spool of the last launch.
- `session/new` starts the agent at once and answers when it is ready. A missing sign-in or a
  blocked start is therefore an error there, not a surprise at the first prompt. When the agent asks
  whether to trust the folder, the error says to run it there once by hand.
- `session/resume` reads the history from the agent's transcript. It takes over an agent that still
  runs. Otherwise the agent starts at the next prompt.
- `/clear` in claude and `/new` in codex give a new conversation id. With codex the notice about it comes with
  the first message after it. The `sessionId` stays, the chain of
  conversations is kept in `session.json`, and replay goes through all of them. What a conversation held
  before the terminal came to it is not the session's, and is not replayed.
- A person's turns are reported like any other: a `user_message`, `running`, the answer, `idle`.
- `session/list` shows only sessions made through ACP, not every conversation on the machine.
  Resuming any other conversation gives `-32002`.

A client learns how a person gets in from `_meta["dk.agentics/attach"]` on the results of
`session/new` and `session/resume`. The command is also in the log, and in every notice that says
the terminal is needed. When no agent runs, `acp attach` starts nothing: it prints the agent's own
command for carrying on without vibecast. While a conversation is open that way, vibecast does not start
an agent on it; the error has the other one's pid.

## Messages and receipts

- Every message id can be found again in the transcript. A prompt is typed with the line
  `[thr:KEY]` in front, and `KEY` is its `messageId`. Other messages use the id of their row, tool
  calls the agent's own tool id. Live updates, replay and a restart therefore agree.
- With an `idempotencyKey`, `KEY` is a hash of the session and that key. "Seen before" means that
  the transcript has it, so a retry is recognized after a restart too. The client's key is never
  sent back.
- A prompt succeeds only when its row has been read in the transcript. A submit hook, or an empty
  input box, proves nothing.
- One prompt is typed at a time, and only when no turn runs. The others wait in vibecast, where they
  can still be cancelled. They also wait while a person is attached; the client gets one notice.
- A prompt has two phases. Until Enter is pressed it can be cleared from the input box, and typed
  again or taken back. From then on it may have been submitted and is never typed again. A line in
  `prompts.jsonl` marks the step, so an owner that was killed leaves no doubt to the next one.
- Text that was typed without Enter is cleared before anything else is typed. While a dialog is open
  or a person is attached that has to wait, and the agent is not ended for it.
- If a submitted prompt has not come after 90 s without any sign of life, the agent is ended. Its
  transcript is then final and decides: there, the prompt succeeded; not there, it failed with
  `not_delivered` and can be sent again. The next prompt starts the agent anew. Nobody's terminal is
  closed this way while they are attached.
- If the agent does not take text for 10 s, because of a dialog for example, the client gets a notice.

What a person types is shown when it is in the transcript, and only when the program marks it as
theirs. Notes from hooks, commands and scheduled work are not shown as somebody's message.

## Permissions and questions

The agent starts in the mode where it asks. A request reaches the client as
`session/request_permission` with "Allow once" and "Reject". Only our own allow option approves;
an error, an unknown option or a lost client does not. The request's tool call has all of the tool's
input in `rawInput`, so that a client can show what an edit changes and not only which file. "Always" is not offered, because we could not
keep the promise. A person can answer in the terminal instead, and the client's request is withdrawn.

A question becomes `elicitation/create` when the client has `elicitation.form`. Otherwise the agent
is told that no form can be shown and that it must ask in its reply. The turn ends and the user
answers with the next prompt, so a client without forms never hangs.

## Cancel and close

- `session/cancel` drops waiting prompts (`-32800`), withdraws open requests, presses Escape, even
  with a person attached, and reports `idle` with `cancelled`. Escape is pressed again after 5 s. If the
  agent has not stopped after 20 s it is ended; the session continues with a new one.
- `$/cancel_request` takes back a prompt that is not submitted yet, and a `session/new` or
  `session/resume` that is not answered yet, also while it waits for another process to let go of the
  session. An agent that was started for the request is ended first.
- `session/close` does the same as `session/cancel`, ends the agent and its tmux, and answers when nothing
  is left. A second close gets its answer at the same time. The conversation remains and can be
  resumed; a resume that comes while the session is being ended waits, and then opens it.

## Errors

| Code | When |
| --- | --- |
| `-32700`, `-32600`, `-32601`, `-32602` | As in JSON-RPC. `-32600` also for a session that is still being opened |
| `-32000` | The agent is not signed in |
| `-32002` | No such session, or not opened on this connection. `data.sessionId` |
| `-32800` | Cancelled by the client |
| `-32022` | Protocol version 1. `data.supported` |
| `-32603` | Everything else, with `data.reason`: `agent_missing`, `needs_terminal`, `not_delivered`, `uncertain` (typed, and the transcript cannot be read), `agent_ended`, `in_use` with `data.pid` |

Work that goes wrong ends with `idle`, `stopReason: "error"` and the same error object. The next prompt
starts a new agent if the old one is gone.

## When the connection drops

A drop is not `session/close`. End of input and SIGTERM are handled alike:

- An idle session with nobody attached: vibecast ends the agent. Nothing is lost, the conversation
  can be resumed.
- A session at work, or with a person attached: tmux and the agent stay. Prompts not yet typed are
  gone, and their clients never got an answer.
- From that moment `session/new`, `session/resume` and `session/prompt` are refused with `-32603`.

`thread exec`, the agent's parent in the pane, prevents orphans. It tries the session's
`worker.lock` each second. The kernel frees that lock when the owner dies, also from SIGKILL. When it
has been free for `--keep` (30 minutes unless told otherwise) and nobody is attached, `thread exec`
takes the lock, ends the agent and then the tmux server. It does so at once when the session's folder has
been removed, because nobody can reach the agent any more. Every `vibecast acp` also clears away, at its
start, a tmux server that has neither an owner nor an agent.

A new `vibecast acp` finds the folder from the `sessionId`, takes the lock and carries on: it reports
the true state, sends the missed messages if the client asks for replay, and asks open requests again.
A session that another living vibecast has is refused with its pid.

## Files

`~/.vibecast/acp/thr_<hash of agent and session id>/` (mode 0700, under `$VIBECAST_HOME` when set).
The layout is that of [threads](threads.md), so `thread hook` and `thread exec` serve both. `thread exec`
minds the lock only when the launch file has `keep`, which `vibecast thread` never writes.

| File | Contents |
| --- | --- |
| `session.json` | Session id, agent, folder, title, chain of conversation ids |
| `prompts.jsonl` | Each prompt with its id and launch, written before it is typed, a line with `entered` just before Enter, and one with `end` when it was given up. Gives replay the original content. A new owner that finds the agent running looks at the last prompt. With `entered`, and not in the transcript, it waits for it. Without, it was not sent, and what is left of it in the input box is cleared |
| `worker.json`, `worker.lock` | Who owns the session. The lock decides, the file only informs |
| `pane.lock`, `held.json` | Who may type |
| `gen-N/` | One launch: settings, hook spool, process ids, exit code. `start.json` has the conversation and the transcript offset at launch, which is where history ends and this agent's work begins |
| `requests/`, `files/`, `tmux`, `home/` | As for threads |

The transcript belongs to the agent and is the only record of the conversation. A session that was
never prompted is removed after a day.

## Codex

Codex 0.170 or later. It runs with the person's own `CODEX_HOME`: sign-in, model and settings are theirs.

- Its own conversation file says what was said, which tools ran and how a turn ended. Hooks give only three
  things: the conversation's id, the receipt for a message, and permission requests. A turn that failed has
  no hook at all.
- The hooks are given on the command line and not written to the person's settings. Codex is asked for their
  hashes (`codex app-server`, `hooks/list`), and exactly those are trusted for the launch. Other hooks, also
  those of the repository, still need the person's approval in codex.
- A side conversation (`/side`) is not followed. Messages wait until it is closed.
- Codex asks before it leaves its sandbox, and not before each command. How wide the sandbox is comes from
  the person's settings; in a folder that codex does not trust it may only read. Where the sandbox cannot
  run, as in many containers, each command fails first and is then asked about.
- A hook's request does not say which call it is about. It is matched on the command.
- Variables that begin with `PKS_` are kept from agents, except `PKS_CODEX_TOKEN`, which codex needs when
  `pks codex` provides its model.
- Codex works in `vibecast acp` only. `vibecast thread` refuses an agent that names its own conversations.

## Limits

Not advertised, or answered with an error: protocol version 1 (`-32022`), MCP servers, system
prompts, images and embedded files, configuration options, titles, fork, delete.

The capabilities sent are exactly `{"session": {}}`. `info.version` is set by the release build,
else it comes from the Go build information.

- Whole messages, no streaming of single words. No thoughts.
- Tool calls have title, kind and status, but no output, diff or location. A subagent's own tool calls
  are not shown.
- The exception is a subagent's call that needs permission. It is shown while it happens and not replayed. Codex
  does not tell how such a call went, so `completed` means that it was allowed.
- Background work is not listed. It only keeps a dropped session alive.
- A command that codex leaves running in the background is `completed` when the turn ends.
- A prompt during a turn waits for the next one; it does not steer the current.
- Branches that a person rewound away from are still replayed.
- A tool the client rejected is `failed`. If the agent's transcript has no end for it, a later replay says
  `cancelled`.
- The same the other way round: a tool that was stopped is `cancelled` live, and a later replay says `failed`
  when that is what the transcript has.
- Opening a session that is open on this connection already is answered at once, so there is nothing to
  cancel.
- When the state folder is removed under a running `vibecast acp`, the session is lost. A prompt gets an
  error and the agent is ended.
- We ask for 12 hours as the longest wait for an answer. With claude it is only known that waits of
  minutes work.

## Tests

Tests use the fake agent (`tools/fake-agent`), never a real one. It has its own conversation file and
words that make it do things: `busy 5`, `tool 2`, `question`, `crash`, `swallow`, `guard CMD`. The tests in
`internal/acp` run the built `vibecast acp` as a client would, and kill it, reopen it and type in its
terminal. They also fail on a data race when that `vibecast` was built with `-race`.

```sh
B=/path/on/disk/bin   # not /tmp, which can be memory
go build -o $B/vibecast . && go build -o $B/vibecast-fake-agent ./tools/fake-agent
VIBECAST_TEST_BIN=$B go test ./internal/agent ./internal/acp
VIBECAST_TEST_BIN=$B go test ./internal/thread    # about 5 minutes
```

With `VIBECAST_TEST_NAMES_ITSELF=1` the tests in `internal/acp` run with a fake that chooses its
conversation ids like codex does. Run them both ways.

By hand:

```sh
mkdir -p $B/fake $B/home
export PATH=$B:$PATH FAKE_AGENT_HOME=$B/fake VIBECAST_HOME=$B/home   # a state folder in memory is refused
(echo '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":2,"info":{"name":"me","version":"0"},"capabilities":{}}}'
 echo '{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"'$PWD'"}}'; sleep 5) |
  vibecast acp --agent fake --keep 0
```

The official kit is [acp-tck](https://github.com/agentclientprotocol/acp-tck). Run it against
`vibecast acp --agent fake --keep 0` twice, with `FAKE_AGENT_HOME` and `VIBECAST_HOME` set through
`--agent-env`:

1. All of it, with `--cancel-prompt 'busy 60'`. The verdict must be CONFORMANT.
2. The tests about permissions, enums, patches, cancel and close, with `--cancel-prompt 'guard true'` and
   the line `guard true` in `$FAKE_AGENT_HOME/always`, so that the fake asks before every prompt. This run
   tests what the first one skips. It is scoped, so its verdict says that requirements are missing;
   what counts is that none failed.

The kit sends its close half a second after the prompt. When the machine is slow the text is not submitted
by then, the prompt is rightly answered `-32800`, and one or two of the close tests are skipped. A launch
makes about six small synced writes, so a stalled disk can also use up the kit's 30 seconds.

Compare the requirements that passed, not only the verdict, since a requirement that was skipped also
counts as conforming. No `thread exec` may be left a few seconds after a run.

A new agent is ready for ACP when it has a `ThreadAdapter`, the two runs pass with a fake that has its habits
(a file `names-itself` in `$FAKE_AGENT_HOME` gives it those of codex), and it has been tried by hand.
