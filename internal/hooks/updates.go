package hooks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/pksorensen/vibecast/internal/acp"
	"github.com/pksorensen/vibecast/internal/agent"
	"github.com/pksorensen/vibecast/internal/types"
	"github.com/pksorensen/vibecast/internal/util"
)

// withUpdates adds "updates" to a metadata event: what happened in the conversation, in the format
// of ACP's session/update. It is the same for every agent, and a receiver needs no other field to
// show the conversation. agentID is the subagent the hook ran in, or "".
//
// A server that does not know the field would pass it on to the viewers with its secrets in it. So
// it is only sent to a server that has said, in an earlier answer to this session, that it takes it.
func withUpdates(sf *types.SessionFile, p map[string]interface{}, agentID string) []byte {
	if !takesUpdates(sf.SessionID) {
		payload, _ := json.Marshal(p)
		return payload
	}
	var events []agent.Event
	now := time.Now()
	lines, _ := p["transcriptLines"].([]map[string]interface{})
	for i, line := range lines {
		raw, err := json.Marshal(line)
		if err != nil {
			continue
		}
		events = append(events, agent.TranscriptEvents(raw, fmt.Sprintf("row%d.%d", now.UnixNano(), i))...)
	}
	if name, _ := p["toolName"].(string); name != "" {
		id, _ := p["toolUseId"].(string)
		input, _ := json.Marshal(p["toolInput"])
		tool := agent.HookTool(id, name, input)
		e := agent.Event{Type: agent.EventToolStarted, At: now, Tool: &tool, Agent: agentID}
		if p["subtype"] == "tool_use_end" {
			// The hook only runs for a tool that worked. A failure is in the transcript.
			e.Type, tool.OK = agent.EventToolEnded, true
		}
		events = append(events, e)
	}
	if updates := acp.Updates(events); len(updates) > 0 {
		p["updates"] = updates
	}
	payload, _ := json.Marshal(p)
	return payload
}

func takesUpdatesFile(streamID string) string {
	return filepath.Join(transcriptCursorDir(streamID), "takes-updates")
}

func takesUpdates(streamID string) bool {
	_, err := os.Stat(takesUpdatesFile(streamID))
	return err == nil
}

// noteTakesUpdates remembers the server's answer for the hooks that come after, each its own process.
func noteTakesUpdates(streamID string, answer []byte) {
	var a struct {
		TakesUpdates bool `json:"takesUpdates"`
	}
	if streamID == "" || json.Unmarshal(answer, &a) != nil || !a.TakesUpdates || takesUpdates(streamID) {
		return
	}
	if err := os.MkdirAll(transcriptCursorDir(streamID), 0o755); err != nil {
		util.DebugLog("[updates] cannot remember the server's answer: %v", err)
		return
	}
	if err := os.WriteFile(takesUpdatesFile(streamID), nil, 0o600); err != nil {
		util.DebugLog("[updates] cannot remember the server's answer: %v", err)
	}
}
