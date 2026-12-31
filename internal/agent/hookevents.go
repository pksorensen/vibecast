package agent

import (
	"encoding/json"
	"strings"
)

// What the hooks of an assembly line job see of a conversation, as the same events a thread has.
// The hooks give every agent's transcript the shape of Claude's.

// TranscriptEvents returns what one row of a transcript tells. fallback is the id of a row that
// has none of its own.
func TranscriptEvents(line []byte, fallback string) []Event {
	r := claudeDialect{}.row(line)
	if r.id == "" {
		r.id = fallback
	}
	s := &terminalSession{rt: Runtime{Whole: true}, d: claudeDialect{}}
	return s.rowEvents(&Cursor{}, transcriptRow{at: r.time, row: r})
}

// HookTool describes the tool call in a hook payload.
func HookTool(id, name string, input json.RawMessage) Tool {
	class := claudeToolClass(name)
	if class == "other" { // the names codex and pi use
		switch strings.ToLower(name) {
		case "bash", "shell", "exec_command", "local_shell":
			class = "shell"
		case "read", "grep", "find", "ls":
			class = "read"
		case "edit", "write", "apply_patch":
			class = "edit"
		}
	}
	return Tool{ID: id, Class: class, Name: name, Summary: claudeToolSummary(input)}
}
