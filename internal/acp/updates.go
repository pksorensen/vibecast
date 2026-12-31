package acp

import (
	"time"

	"github.com/pksorensen/vibecast/internal/agent"
)

// atMeta is when it happened. Hooks run side by side, so a receiver cannot trust the order it gets them in.
const atMeta = "dk.agentics/at"

const titleMax = 10_000

// Updates turns events into what `session/update` has in its "update" field, for a receiver that
// is told over something else than an ACP connection. It keeps nothing between calls: a tool that
// ended may have been reported as started in an earlier one, and is then only its id and status.
//
// The receiver hides secrets, so a title is not cut to size here: half a secret looks like none.
func Updates(events []agent.Event) []map[string]any {
	var out []map[string]any
	var t timeline
	for _, e := range events {
		var u map[string]any
		if item := t.apply(e, nil); item != nil {
			u = entryUpdate(item)
			if item.Kind == toolEntry {
				u["title"] = toolTitle(item, titleMax)
			}
		} else if e.Type == agent.EventToolEnded && e.Agent == "" && e.Tool.ID != "" && t.get(toolEntry, e.Tool.ID) == nil {
			status := toolCompleted
			if !e.Tool.OK {
				status = toolFailed
			}
			u = map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": e.Tool.ID, "status": string(status)}
		} else {
			continue
		}
		at := e.At
		if at.IsZero() {
			at = time.Now()
		}
		u["_meta"] = map[string]any{atMeta: stamp(at)}
		out = append(out, u)
	}
	return out
}
