package cmd

import (
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/pksorensen/vibecast/internal/acp"
	"github.com/pksorensen/vibecast/internal/agent"
	"github.com/pksorensen/vibecast/internal/thread"
)

const acpUsage = `usage: vibecast acp [--agent claude|codex|fake] [--keep 30m]
       vibecast acp list [--json]
       vibecast acp attach SESSION`

// RunACP handles "vibecast acp": the Agent Client Protocol on stdin and stdout.
func RunACP(args []string) {
	os.Exit(runACP(args))
}

func runACP(args []string) int {
	fail := func(err any) int {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(args) > 0 {
		switch {
		case args[0] == "list" && (len(args) == 1 || len(args) == 2 && args[1] == "--json"):
			found, err := acp.List(acp.StateDir(), "", "")
			if err != nil {
				return fail(err)
			}
			if len(args) == 2 {
				err = thread.PrintJSON(os.Stdout, map[string]any{"sessions": found})
			} else {
				for _, s := range found {
					fmt.Printf("%s  %s  %s  running=%t  %s  %s\n", s.SessionID, s.AgentKind, s.UpdatedAt.Local().Format(time.DateTime), s.Running, s.Folder, s.Title)
				}
			}
			if err != nil {
				return fail(err)
			}
			return 0
		case args[0] == "attach" && len(args) == 2:
			if err := acp.Attach(acp.StateDir(), args[1], os.Stdout); err != nil {
				return fail(err)
			}
			return 0
		}
	}

	kind, keep := agent.KindClaude, 30*time.Minute
	for i := 0; i < len(args); i += 2 {
		if i+1 == len(args) {
			return fail(acpUsage)
		}
		switch args[i] {
		case "--agent":
			kind = agent.Kind(args[i+1])
		case "--keep":
			d, err := time.ParseDuration(args[i+1])
			if args[i+1] == "0" {
				d, err = 0, nil
			}
			if err != nil || d < 0 {
				return fail(acpUsage)
			}
			keep = d
		default:
			return fail(acpUsage)
		}
	}
	a, err := agent.ThreadFor(kind)
	if err != nil {
		return fail(err)
	}

	// Only the protocol may reach stdout, so nothing else gets hold of it.
	out := os.Stdout
	os.Stdout = os.Stderr
	log.SetOutput(os.Stderr)
	log.SetFlags(log.LstdFlags | log.LUTC)

	stop := make(chan struct{})
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		log.Printf("%v: leaving", <-signals)
		close(stop)
	}()
	// Without this, writing to a client that has gone would kill us before the sessions are looked
	// after. It is caught and not ignored, because the agent would inherit that.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	acp.Serve(acp.Options{Agent: a, State: acp.StateDir(), Keep: keep}, os.Stdin, out, stop)
	return 0
}
