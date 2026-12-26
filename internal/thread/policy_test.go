package thread

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRemoteInputSwitchedOffWhileAwake(t *testing.T) {
	f := setup(t)
	f.env = append(f.env, "VIBECAST_THREAD_IDLE=20s")
	f.policyFile = filepath.Join(f.root, "policy.json")
	set := func(text string) {
		if err := os.WriteFile(f.policyFile, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	set("{ \"remote\": true, // as the runner allows\n \"projects\": [\"a/b\",], }")
	f.p.say("message-1", "one")
	r := f.wake()
	f.p.untilEvent("turn.ended", 1)

	set(`{"remote": false}`)
	f.p.say("message-2", "two")
	f.p.push(map[string]any{"itemId": "command-1", "kind": "command", "type": "sleep"})
	time.Sleep(4 * time.Second)
	if n := len(f.p.all("turn.started")); n != 1 || len(f.p.all("agent.exited")) > 0 || f.p.acks["command-1"] != "" {
		t.Fatalf("input was taken in while it was switched off\n%s", f.p.dump())
	}

	set(`{"remote": true}`)
	f.p.untilEvent("turn.ended", 2)
	f.once("message-2")
	r.exits(ExitSlept)
}

func TestPolicyFile(t *testing.T) {
	for text, want := range map[string]bool{
		`{}`:                              true,
		`{"remote": true}`:                true,
		"/* a */ {\"remote\": true, // b": false,
		"/* a */ {\"remote\": true, // b\n \"name\": \"// \\\" , }\", \"agents\": [\"x\", ], }": true,
		`{"remote": false}`:       false,
		`{"remote": false,} // x`: false,
		`{"remote": "no"}`:        false,
		`{"remote": true`:         false,
		`/* {"remote": true}`:     false,
		``:                        false,
	} {
		file := filepath.Join(t.TempDir(), "policy.json")
		_ = os.WriteFile(file, []byte(text), 0o600)
		if got := (&worker{spec: &Spec{PolicyFile: file}}).remoteAllowed(); got != want {
			t.Errorf("%s: %t", text, got)
		}
	}
	if (&worker{spec: &Spec{PolicyFile: filepath.Join(t.TempDir(), "none")}}).remoteAllowed() {
		t.Error("a missing file allows input")
	}
	var v map[string]any
	if err := json.Unmarshal(plainJSON([]byte(`{"a": "http://x/*y*/", "b": [1, 2, ]}`)), &v); err != nil || v["a"] != "http://x/*y*/" {
		t.Errorf("%v %v", v, err)
	}
}
