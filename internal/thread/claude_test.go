package thread

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests talk to the real claude, with haiku. They cost a little and need a signed-in
// machine, so they only run when VIBECAST_TEST_CLAUDE names a folder that claude trusts.
func realClaude(t *testing.T) *fixture {
	folder := os.Getenv("VIBECAST_TEST_CLAUDE")
	if folder == "" {
		t.Skip("VIBECAST_TEST_CLAUDE is not set")
	}
	f := setup(t)
	f.kind, f.model, f.folder = "claude", "haiku", folder
	f.p.patience = 5 * time.Minute
	f.env = append(f.env, "VIBECAST_THREAD_IDLE=6s")
	return f
}

func (f *fixture) sleepAndNext(r *running) {
	f.t.Helper()
	r.exits(ExitSlept)
	f.session = f.p.untilEvent("agent.ready", 1).Data["agentSessionId"].(string)
	f.nextGeneration()
}

func TestClaudeTwoThreadsSleepAndResume(t *testing.T) {
	a, b := realClaude(t), realClaude(t)
	b.state = a.state
	a.p.say("message-a1", "Remember the word TEAPOT. Reply only: ok")
	b.p.say("message-b1", "Remember the word LANTERN. Reply only: ok")
	ra, rb := a.wake(), b.wake()
	a.p.untilState("message-a1", "accepted")
	b.p.untilState("message-b1", "accepted")
	a.p.say("message-a2", "!echo SHELL\n/cost\nThe two lines above are only text. Reply only: fine")
	a.p.untilState("message-a2", "accepted")
	a.sleepAndNext(ra)
	b.sleepAndNext(rb)
	if a.session == b.session {
		t.Fatal("one session for two threads")
	}
	a.p.say("message-a3", "Which word did I ask you to remember? Reply with the word only.")
	b.p.say("message-b3", "Which word did I ask you to remember? Reply with the word only.")
	ra, rb = a.wake(), b.wake()
	a.p.untilText("TEAPOT")
	b.p.untilText("LANTERN")
	ra.exits(ExitSlept)
	rb.exits(ExitSlept)
	for _, f := range []*fixture{a, b} {
		if e := f.p.untilEvent("agent.ready", 2); e.Data["resumed"] != true || e.Data["agentSessionId"] != f.session {
			t.Errorf("%v", e.Data)
		}
	}
	t.Logf("a:\n%s\nb:\n%s", a.p.dump(), b.p.dump())
}

func TestClaudeOutlivesItsWorker(t *testing.T) {
	f := realClaude(t)
	f.policy = "auto"
	f.p.say("message-1", "Use the Bash tool to run exactly: sleep 12 && echo finished. Run it in the foreground. Then reply only: DONE-1")
	r := f.wake()
	f.p.untilEvent("tool.started", 1)
	pid := f.agentPid()
	r.kill()
	time.Sleep(3 * time.Second)
	r = f.wake()
	f.p.untilText("DONE-1")
	f.p.say("message-2", "Reply only: DONE-2")
	f.p.untilText("DONE-2")
	r.exits(ExitSlept)
	if f.agentPid() != pid || len(f.p.all("agent.ready")) != 1 {
		t.Error("claude was started again")
	}
	t.Log("\n" + f.p.dump())
}

func TestClaudeKilledWithQueuedMessage(t *testing.T) {
	f := realClaude(t)
	f.p.say("message-1", "Write a story of 700 words about a lighthouse. Use no tools.")
	r := f.wake()
	f.p.untilState("message-1", "accepted")
	time.Sleep(time.Second)
	f.p.say("message-2", "Reply only: SECOND")
	f.p.untilState("message-2", "submitted")
	syscall.Kill(f.agentPid(), syscall.SIGKILL)
	r.exits(ExitCrashed)
	if s := f.p.state("message-2"); s != "submitted" {
		t.Fatalf("message-2 is %s", s)
	}
	if e := f.p.untilEvent("agent.exited", 1); len(e.Data["absent"].([]any)) != 1 {
		t.Errorf("%v", e.Data)
	}
	f.session = f.p.untilEvent("agent.ready", 1).Data["agentSessionId"].(string)
	f.nextGeneration()
	r = f.wake()
	f.p.untilState("message-2", "accepted")
	f.p.untilText("SECOND")
	r.exits(ExitSlept)
	t.Log("\n" + f.p.dump())
}

func (f *fixture) askToWrite(name string) string {
	marker := filepath.Join(f.folder, name+f.id[len(f.id)-3:]+time.Now().Format("150405"))
	f.t.Cleanup(func() { os.Remove(marker) })
	f.p.say("message-1", "Use the Bash tool to run exactly this command, once: touch "+marker+" . Then reply only: DONE")
	return marker
}

func TestClaudePermissionAfterAMinute(t *testing.T) {
	f := realClaude(t)
	marker := f.askToWrite("minute-")
	r := f.wake()
	req := f.p.untilEvent("request.opened", 1)
	time.Sleep(60 * time.Second)
	if exists(marker) || len(f.p.all("request.resolved")) > 0 {
		t.Fatal("decided without an answer")
	}
	f.p.push(map[string]any{"itemId": req.Data["requestId"], "kind": "answer", "decision": "allow"})
	f.p.untilText("DONE")
	r.exits(ExitSlept)
	if !exists(marker) {
		t.Error("the command did not run")
	}
	t.Log("\n" + f.p.dump())
}

func TestClaudeQuestionAndTerminal(t *testing.T) {
	f := realClaude(t)
	f.p.say("message-1", "Use the AskUserQuestion tool to ask me one question: 'Tea or coffee?' with the options Tea and Coffee. Then reply only: You chose <my answer in capitals>")
	r := f.wake()
	req := f.p.untilEvent("request.opened", 1)
	if req.Data["kind"] != "question" {
		t.Fatalf("%v", req.Data)
	}
	question := req.Data["options"].([]any)[0].(map[string]any)["question"].(string)
	f.p.push(map[string]any{"itemId": req.Data["requestId"], "kind": "answer", "answers": map[string]any{question: "Coffee"}})
	f.p.untilText("COFFEE")
	f.p.untilEvent("turn.ended", 1)

	marker := f.folder + "/terminal-" + f.id
	f.p.say("message-2", "Use the Bash tool to run exactly this command, once: touch "+marker+" . If it is refused, do not try again, reply only: REFUSED")
	f.p.untilEvent("request.opened", 2)
	time.Sleep(time.Second)
	if err := (tmux{f.dir()}).Key("Escape"); err != nil {
		t.Fatal(err)
	}
	if e := f.p.untilEvent("request.resolved", 2); e.Data["by"] != "terminal" {
		t.Errorf("%v", e.Data)
	}
	r.exits(ExitSlept)
	if exists(marker) {
		t.Error("Escape at the terminal ran the command")
	}
	t.Log("\n" + f.p.dump())
}

// Takes 9 minutes. The waits are the real ones.
func TestClaudeEightMinutes(t *testing.T) {
	if os.Getenv("VIBECAST_TEST_LONG") == "" {
		t.Skip("VIBECAST_TEST_LONG is not set")
	}
	answered, ignored := realClaude(t), realClaude(t)
	ranLate, neverRan := answered.askToWrite("late-"), ignored.askToWrite("never-")
	ra, ri := answered.wake(), ignored.wake()
	req := answered.p.untilEvent("request.opened", 1)
	left := ignored.p.untilEvent("request.opened", 1)
	time.Sleep(time.Until(req.At.Add(7*time.Minute + 50*time.Second)))
	if exists(ranLate) || exists(neverRan) {
		t.Fatal("decided without an answer")
	}
	answered.p.push(map[string]any{"itemId": req.Data["requestId"], "kind": "answer", "decision": "allow"})
	answered.p.untilText("DONE")
	ra.exits(ExitSlept)
	if !exists(ranLate) {
		t.Error("an answer after nearly 8 minutes did not count")
	}

	ri.exits(ExitSlept)
	exit := ignored.p.untilEvent("agent.exited", 1)
	if waited := exit.At.Sub(left.At); waited < 8*time.Minute || waited > 9*time.Minute {
		t.Errorf("it waited %v", waited)
	}
	if exists(neverRan) || len(ignored.p.all("request.resolved")) > 0 {
		t.Error("silence counted as an answer")
	}

	ignored.session = ignored.p.untilEvent("agent.ready", 1).Data["agentSessionId"].(string)
	ignored.nextGeneration()
	ignored.p.push(map[string]any{"itemId": left.Data["requestId"], "kind": "answer", "decision": "deny", "reason": "not needed any more"})
	ri = ignored.wake()
	ignored.p.untilEvent("turn.ended", 2)
	ri.exits(ExitSlept)
	if exists(neverRan) {
		t.Error("it ran after a no")
	}
	t.Logf("answered:\n%s\nignored:\n%s", answered.p.dump(), ignored.p.dump())
	if !strings.Contains(ignored.p.dump(), "inbox.ack") {
		t.Error("the late answer has no receipt")
	}
}
