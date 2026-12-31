package acp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/pksorensen/vibecast/internal/agent"
)

// Version 2 of the protocol, and nothing else of it than what we do.

const (
	protocolVersion      = 2
	codeSignIn           = -32000
	codeNoSession        = -32002
	codeUnsupported      = -32022
	codeRequestCancelled = -32800

	allowOption  = "allow-once"
	rejectOption = "reject-once"
	attachMeta   = "dk.agentics/attach"
)

type v2 struct {
	hub  *hub
	conn *conn

	greeted bool // initialize was answered
	settled bool // another request came, and initialize can no longer be repeated

	mu    sync.Mutex
	forms bool
	calls map[string]string // our open request for each request of an agent
	undo  map[string]func() // what $/cancel_request does to a request that is not answered yet
}

// Serve speaks the protocol until the client leaves or stop is closed. The sessions are looked
// after when it returns.
func Serve(o Options, in io.Reader, out io.Writer, stop <-chan struct{}) {
	h := newHub(o)
	c := newConn(in, out)
	f := &v2{hub: h, conn: c, calls: map[string]string{}, undo: map[string]func(){}}
	h.front = f
	go sweep(o.State)
	read := make(chan struct{})
	go func() {
		c.serve(f)
		close(read)
	}()
	select {
	case <-read:
	case <-c.broken:
	case <-stop:
	}
	h.drop()
	c.flush(time.Second)
}

// ── From the client ──────────────────────────────────────────────────────────

type object = map[string]json.RawMessage

func isNull(raw json.RawMessage) bool { return len(raw) == 0 || string(raw) == "null" }

func badParams(format string, args ...any) *rpcError {
	return &rpcError{Code: codeBadParams, Message: fmt.Sprintf(format, args...)}
}

// text reads a string field. Missing and null are the same.
func text(o object, name string) (string, *rpcError) {
	if isNull(o[name]) {
		return "", nil
	}
	var s string
	if json.Unmarshal(o[name], &s) != nil {
		return "", badParams("%s must be a string", name)
	}
	return s, nil
}

func (f *v2) request(id, method string, params json.RawMessage, reply func(any, *rpcError)) {
	var o object
	bad := json.Unmarshal(params, &o) != nil || o == nil
	if method == "initialize" {
		if f.settled {
			reply(nil, &rpcError{Code: codeInvalidRequest, Message: "initialize comes first, and once"})
			return
		}
		if bad {
			reply(nil, badParams("params must be an object"))
			return
		}
		reply(f.initialize(o))
		return
	}
	if !f.greeted {
		reply(nil, &rpcError{Code: codeInvalidRequest, Message: "send initialize first"})
		return
	}
	f.settled = true
	handle := map[string]func(string, object, func(any, *rpcError)){
		"session/new": f.newSession, "session/resume": f.resumeSession, "session/prompt": f.prompt,
		"session/list": f.list, "session/close": f.close,
	}[method]
	switch {
	case handle == nil:
		reply(nil, &rpcError{Code: codeNoMethod, Message: "there is no method " + firstLine(method, 80)})
	case bad && len(params) > 0 && !(isNull(params) && method == "session/list"):
		reply(nil, badParams("params must be an object"))
	default:
		handle(id, o, reply)
	}
}

func (f *v2) notification(method string, params json.RawMessage) {
	var o object
	if !f.greeted || json.Unmarshal(params, &o) != nil {
		return
	}
	switch method {
	case "session/cancel":
		if id, err := text(o, "sessionId"); err == nil {
			f.hub.cancel(id)
		}
	case "$/cancel_request":
		if key, ok := idKey(o["requestId"]); ok {
			f.mu.Lock()
			undo := f.undo[key]
			f.mu.Unlock()
			if undo != nil {
				undo()
			}
		}
	}
}

// cancellable keeps what takes back a request until it is answered.
func (f *v2) cancellable(id string, reply func(any, *rpcError), start func(reply func(any, *rpcError)) (undo func())) {
	answered := false
	undo := start(func(result any, err *rpcError) {
		f.mu.Lock()
		answered = true
		delete(f.undo, id)
		f.mu.Unlock()
		reply(result, err)
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	if !answered {
		f.undo[id] = undo
	}
}

func (f *v2) initialize(o object) (any, *rpcError) {
	var version int
	if isNull(o["protocolVersion"]) || json.Unmarshal(o["protocolVersion"], &version) != nil || version < 0 || version > 65535 {
		return nil, badParams("protocolVersion must be a whole number")
	}
	if version < protocolVersion {
		return nil, &rpcError{Code: codeUnsupported, Message: "only protocol version 2 is supported",
			Data: map[string]any{"requested": version, "supported": []int{protocolVersion}}}
	}
	var info struct{ Name, Version *string }
	var caps struct {
		Elicitation struct{ Form json.RawMessage }
	}
	if version == protocolVersion { // a later version may have changed these
		if json.Unmarshal(o["info"], &info) != nil || info.Name == nil || info.Version == nil {
			return nil, badParams("info must have a name and a version")
		}
		if raw := bytes.TrimSpace(o["capabilities"]); !isNull(raw) && raw[0] != '{' {
			return nil, badParams("capabilities must be an object")
		}
	}
	_ = json.Unmarshal(o["capabilities"], &caps) // a capability we cannot read is one the client does not have
	f.mu.Lock()
	f.forms = strings.HasPrefix(string(caps.Elicitation.Form), "{")
	f.mu.Unlock()
	f.greeted = true
	return map[string]any{
		"protocolVersion": protocolVersion,
		"info":            map[string]any{"name": "vibecast", "version": buildVersion()},
		"capabilities":    map[string]any{"session": map[string]any{}},
	}, nil
}

// Version is set by the release build.
var Version string

func buildVersion() string {
	if Version != "" {
		return Version
	}
	if b, ok := debug.ReadBuildInfo(); ok && b.Main.Version != "" && b.Main.Version != "(devel)" {
		return b.Main.Version
	}
	return "dev"
}

// folder checks what session/new and session/resume have in common.
func folder(o object) (string, *rpcError) {
	cwd, err := text(o, "cwd")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(cwd) {
		return "", badParams("cwd must be an absolute path")
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return "", badParams("cwd is not a folder on this machine")
	}
	var servers []json.RawMessage
	if !isNull(o["mcpServers"]) && (json.Unmarshal(o["mcpServers"], &servers) != nil || len(servers) > 0) {
		return "", badParams("mcpServers are not supported; configure them in the agent")
	}
	if !isNull(o["systemPrompt"]) {
		return "", badParams("systemPrompt is not supported")
	}
	return filepath.Clean(cwd), nil
}

func opened(id string) map[string]any {
	return map[string]any{"_meta": map[string]any{attachMeta: AttachCommand(id)}}
}

func (f *v2) newSession(id string, o object, reply func(any, *rpcError)) {
	cwd, bad := folder(o)
	if bad != nil {
		reply(nil, bad)
		return
	}
	f.cancellable(id, reply, func(reply func(any, *rpcError)) func() {
		return f.hub.create(cwd, func(session string, err *Problem) {
			if err != nil {
				reply(nil, wireError(err, ""))
				return
			}
			result := opened(session)
			result["sessionId"] = session
			reply(result, nil)
		})
	})
}

func (f *v2) resumeSession(id string, o object, reply func(any, *rpcError)) {
	session, bad := sessionID(o)
	if bad != nil {
		reply(nil, bad)
		return
	}
	cwd, bad := folder(o)
	replay := !isNull(o["replayFrom"])
	if bad == nil && replay {
		var from object
		if json.Unmarshal(o["replayFrom"], &from) != nil || string(from["type"]) != `"start"` {
			bad = badParams(`replayFrom must have the type "start"`)
		}
	}
	if bad != nil {
		reply(nil, bad)
		return
	}
	f.cancellable(id, reply, func(reply func(any, *rpcError)) func() {
		return f.hub.open(session, cwd, replay, func(err *Problem) {
			if err != nil {
				reply(nil, wireError(err, session))
				return
			}
			reply(opened(session), nil)
		})
	})
}

func sessionID(o object) (string, *rpcError) {
	id, err := text(o, "sessionId")
	if err == nil && id == "" {
		err = badParams("sessionId is missing")
	}
	return id, err
}

func (f *v2) prompt(id string, o object, reply func(any, *rpcError)) {
	session, bad := sessionID(o)
	if bad != nil {
		reply(nil, bad)
		return
	}
	said, bad := typedText(o["prompt"])
	key, badKey := text(o, "idempotencyKey")
	if bad == nil {
		bad = badKey
	}
	if n := len([]rune(key)); bad == nil && !isNull(o["idempotencyKey"]) && (n < 1 || n > 255) {
		bad = badParams("idempotencyKey must have 1 to 255 characters")
	}
	if bad != nil {
		reply(nil, bad)
		return
	}
	f.cancellable(id, reply, func(reply func(any, *rpcError)) func() {
		return f.hub.prompt(session, key, said, o["prompt"], func(message string, err *Problem) {
			if err != nil {
				reply(nil, wireError(err, session))
				return
			}
			reply(map[string]any{"messageId": message}, nil)
		})
	})
}

// typedText is what the agent gets for a prompt's blocks.
func typedText(raw json.RawMessage) (string, *rpcError) {
	var blocks []object
	if json.Unmarshal(raw, &blocks) != nil || len(blocks) == 0 {
		return "", badParams("prompt must be a list with at least one block")
	}
	var parts []string
	for _, b := range blocks {
		kind, err := text(b, "type")
		if err != nil {
			return "", err
		}
		switch kind {
		case "text":
			s, err := text(b, "text")
			if err != nil || isNull(b["text"]) {
				return "", badParams("a text block must have a text")
			}
			parts = append(parts, s)
		case "resource_link":
			uri, err := text(b, "uri")
			name, err2 := text(b, "name")
			if err != nil || err2 != nil || uri == "" || isNull(b["name"]) {
				return "", badParams("a resource_link must have a name and a uri")
			}
			parts = append(parts, "["+name+"]("+uri+")")
		default:
			return "", badParams("content of type %q is not supported", firstLine(kind, 40))
		}
	}
	return strings.Join(parts, "\n"), nil
}

func (f *v2) list(_ string, o object, reply func(any, *rpcError)) {
	cwd, bad := text(o, "cwd")
	if bad == nil && cwd != "" && !filepath.IsAbs(cwd) || bad == nil && cwd == "" && !isNull(o["cwd"]) {
		bad = badParams("cwd must be an absolute path")
	}
	if bad == nil && !isNull(o["cursor"]) {
		bad = badParams("this cursor is not from here; a list has one page")
	}
	if bad != nil {
		reply(nil, bad)
		return
	}
	if cwd != "" {
		cwd = filepath.Clean(cwd)
	}
	found, err := List(f.hub.State, f.hub.Agent.Kind(), cwd)
	if err != nil {
		reply(nil, &rpcError{Code: codeInternal, Message: firstLine(err.Error(), 400)})
		return
	}
	sessions := []any{}
	for _, l := range found {
		one := map[string]any{"sessionId": l.SessionID, "cwd": l.Folder, "updatedAt": stamp(l.UpdatedAt)}
		if l.Title != "" {
			one["title"] = l.Title
		}
		sessions = append(sessions, one)
	}
	reply(map[string]any{"sessions": sessions}, nil)
}

func (f *v2) close(_ string, o object, reply func(any, *rpcError)) {
	session, bad := sessionID(o)
	if bad != nil {
		reply(nil, bad)
		return
	}
	f.hub.close(session, func() { reply(map[string]any{}, nil) })
}

// wireError gives a problem its code.
func wireError(p *Problem, session string) *rpcError {
	e := &rpcError{Code: codeInternal, Message: p.Message}
	if e.Message == "" {
		e.Message = "it did not work"
	}
	switch p.Kind {
	case badInput:
		e.Code = codeBadParams
	case stillOpening:
		e.Code = codeInvalidRequest
	case signIn:
		e.Code = codeSignIn
	case cancelled:
		e.Code = codeRequestCancelled
	case noSession:
		e.Code = codeNoSession
		if session != "" {
			e.Data = map[string]any{"sessionId": session}
		}
	case internal:
	default:
		data := map[string]any{"reason": string(p.Kind)}
		if p.Pid != 0 {
			data["pid"] = p.Pid
		}
		e.Data = data
	}
	return e
}

// ── To the client ────────────────────────────────────────────────────────────

func (f *v2) update(session, kind string, fields map[string]any) {
	fields["sessionUpdate"] = kind
	f.conn.notify("session/update", map[string]any{"sessionId": session, "update": fields})
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func textBlocks(s string) []any { return []any{map[string]any{"type": "text", "text": s}} }

func (f *v2) entry(session string, e *entry) {
	f.conn.notify("session/update", map[string]any{"sessionId": session, "update": entryUpdate(e)})
}

func entryUpdate(e *entry) map[string]any {
	switch e.Kind {
	case userEntry:
		var content any = textBlocks(e.Text)
		if e.Blocks != nil {
			content = e.Blocks
		}
		return map[string]any{"sessionUpdate": "user_message", "messageId": e.ID, "content": content}
	case agentEntry:
		return map[string]any{"sessionUpdate": "agent_message", "messageId": e.ID, "content": textBlocks(e.Text)}
	default:
		u := toolFields(e)
		u["sessionUpdate"] = "tool_call_update"
		return u
	}
}

func toolFields(e *entry) map[string]any {
	kind := map[string]string{"shell": "execute", "read": "read", "edit": "edit", "web": "fetch"}[e.Tool.Class]
	if kind == "" {
		kind = "other"
	}
	status := string(e.Status)
	if e.Status == toolRunning {
		status = "in_progress"
	}
	return map[string]any{"toolCallId": e.ID, "name": e.Tool.Name, "title": toolTitle(e, 120), "kind": kind, "status": status}
}

func toolTitle(e *entry, max int) string {
	if s := firstLine(e.Tool.Summary, max); s != "" {
		return e.Tool.Name + ": " + s
	}
	return e.Tool.Name
}

func (f *v2) state(session string, st workState, how outcome, why *Problem) {
	fields := map[string]any{"state": string(st)}
	switch how {
	case completed:
		fields["stopReason"] = "end_turn"
	case interrupted:
		fields["stopReason"] = "cancelled"
	case failed:
		fields["stopReason"] = "error"
		if why == nil {
			why = problem(internal, "the agent stopped")
		}
		fields["error"] = wireError(why, session)
	}
	f.update(session, "state_update", fields)
}

func (f *v2) info(session, title string, updated time.Time) {
	fields := map[string]any{"updatedAt": stamp(updated)}
	if title != "" {
		fields["title"] = title
	}
	f.update(session, "session_info_update", fields)
}

func (f *v2) notice(session, title, detail string) {
	f.update(session, "notice", map[string]any{"severity": "warning", "title": title, "description": detail})
}

func (f *v2) replayed(session string) { f.update(session, "replay_complete", map[string]any{}) }

func (f *v2) canShowForms() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.forms
}

func (f *v2) ask(session string, r *agent.Request, tool *entry) {
	if r.Kind == "question" {
		f.askQuestion(session, r, tool)
		return
	}
	params := map[string]any{
		"sessionId": session,
		"title":     "Allow " + r.Title + "?",
		"options": []any{
			map[string]any{"optionId": allowOption, "name": "Allow once", "kind": "allow_once"},
			map[string]any{"optionId": rejectOption, "name": "Reject", "kind": "reject_once"},
		},
	}
	if r.Detail != "" {
		params["description"] = r.Detail
	}
	if tool != nil {
		call := toolFields(tool)
		if len(r.Input) > 0 {
			call["rawInput"] = r.Input // nobody should have to allow an edit they cannot see
		}
		params["subject"] = map[string]any{"type": "tool_call", "toolCall": call}
	}
	f.call(session, r.ID, "session/request_permission", params, func(result json.RawMessage) agent.Answer {
		var got struct {
			Outcome struct{ Outcome, OptionID string }
		}
		if json.Unmarshal(result, &got) == nil && got.Outcome.Outcome == "selected" && got.Outcome.OptionID == allowOption {
			return agent.Answer{Decision: "allow"}
		}
		return agent.Answer{Decision: "deny"} // whatever else it says, it is not a yes
	})
}

func (f *v2) call(session, request, method string, params any, read func(json.RawMessage) agent.Answer) {
	f.mu.Lock() // an answer waits until its request is known
	defer f.mu.Unlock()
	f.calls[request] = f.conn.call(method, params, func(result json.RawMessage, err *rpcError) {
		f.mu.Lock()
		delete(f.calls, request)
		f.mu.Unlock()
		a := agent.Answer{Decision: "deny"}
		if err == nil {
			a = read(result)
		}
		f.hub.answer(session, request, a)
	})
}

func (f *v2) withdraw(session, request string) {
	f.mu.Lock()
	id, open := f.calls[request]
	delete(f.calls, request)
	f.mu.Unlock()
	if open {
		f.conn.forget(id)
		f.conn.notify("$/cancel_request", map[string]any{"requestId": id})
	}
}

// askQuestion shows an agent's questions as a form, with a field q1, q2, … for each.
func (f *v2) askQuestion(session string, r *agent.Request, tool *entry) {
	var questions []agent.Question
	_ = json.Unmarshal(r.Options, &questions)
	fields, required := map[string]any{}, []string{}
	for i, q := range questions {
		var choices []any
		for _, o := range q.Options {
			c := map[string]any{"const": o.Label, "title": o.Label}
			if o.Description != "" {
				c["description"] = o.Description
			}
			choices = append(choices, c)
		}
		field := map[string]any{"type": "string", "description": q.Question}
		if q.Header != "" {
			field["title"] = q.Header
		}
		if q.MultiSelect && len(choices) > 0 {
			field["type"], field["minItems"], field["items"] = "array", 1, map[string]any{"anyOf": choices}
		} else if len(choices) > 0 {
			field["oneOf"] = choices
		} else {
			field["minLength"] = 1
		}
		name := fmt.Sprintf("q%d", i+1)
		fields[name] = field
		required = append(required, name)
	}
	params := map[string]any{
		"sessionId": session, "mode": "form", "message": r.Detail,
		"requestedSchema": map[string]any{"type": "object", "properties": fields, "required": required},
	}
	if tool != nil {
		params["toolCallId"] = tool.ID
	}
	f.call(session, r.ID, "elicitation/create", params, func(result json.RawMessage) agent.Answer {
		var got struct {
			Action  string
			Content object
		}
		if json.Unmarshal(result, &got) == nil && got.Action == "accept" {
			answers := make([]json.RawMessage, len(questions))
			for i := range questions {
				if answers[i] = got.Content[fmt.Sprintf("q%d", i+1)]; answers[i] == nil {
					answers[i] = nullID
				}
			}
			raw, _ := json.Marshal(answers)
			if a, err := (agent.Answer{Answers: raw}).Check(r); err == nil {
				return a
			}
		}
		return agent.Answer{Decision: "deny"}
	})
}
