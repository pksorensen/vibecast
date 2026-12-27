package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/pksorensen/vibecast/internal/thread"
)

const threadUsage = `usage: vibecast thread run --spec FILE
       vibecast thread list --state DIR [--json]
       vibecast thread attach ID [--state DIR]
       vibecast thread release ID [--state DIR]`

// RunThread handles "vibecast thread": long-lived conversations, started by a runner.
func RunThread(args []string) {
	os.Exit(runThread(args))
}

func runThread(args []string) int {
	fail := func(err any) int {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(args) == 0 {
		return fail(threadUsage)
	}
	// Two entries for vibecast itself: the hooks' command, and the agent's parent in the pane.
	switch {
	case args[0] == "hook" && len(args) == 1:
		if err := thread.Hook(os.Stdin, os.Stdout); err != nil {
			return fail(err)
		}
		return 0
	case args[0] == "exec" && len(args) == 2:
		return thread.Exec(args[1])
	}

	var id, state, spec string
	asJSON := false
	for i := 1; i < len(args); i++ {
		value := func() string {
			if i++; i < len(args) {
				return args[i]
			}
			return ""
		}
		switch a := args[i]; {
		case a == "--state":
			state = value()
		case a == "--spec":
			spec = value()
		case a == "--json":
			asJSON = true
		case id == "" && a != "" && a[0] != '-':
			id = a
		default:
			return fail(threadUsage)
		}
	}
	switch {
	case args[0] == "run" && spec != "":
		return thread.Run(spec)
	case args[0] == "list" && state != "":
		found, err := thread.List(state)
		if err != nil {
			return fail(err)
		}
		if asJSON {
			err = thread.PrintJSON(os.Stdout, map[string]any{"threads": found})
		} else {
			for _, t := range found {
				fmt.Printf("%s  generation %d  %s  worker %d alive=%t  agent alive=%t\n", t.ThreadID, t.Generation, t.AgentKind, t.Pid, t.Alive, t.AgentAlive)
			}
		}
		if err != nil {
			return fail(err)
		}
	case args[0] == "attach" && id != "":
		if err := thread.Attach(state, id); err != nil {
			return fail(err)
		}
	case args[0] == "release" && id != "":
		if err := thread.Release(state, id, os.Stdout); err != nil {
			return fail(err)
		}
	default:
		return fail(threadUsage)
	}
	return 0
}

const agentsUsage = `usage: vibecast agents probe [--json]
       vibecast agents choices [--json]`

// RunAgents handles "vibecast agents".
func RunAgents(args []string) {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	asJSON := len(args) > 1 && args[1] == "--json"
	printJSON := func(agents any) {
		if err := thread.PrintJSON(os.Stdout, map[string]any{"agents": agents}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	switch name {
	case "probe":
	case "choices":
		found := thread.Choices()
		if asJSON {
			printJSON(found)
			return
		}
		for _, a := range found {
			for _, m := range a.Models {
				fmt.Printf("%s %s efforts=%s\n", a.Kind, m.ID, strings.Join(m.Efforts, ","))
			}
		}
		return
	default:
		fmt.Fprintln(os.Stderr, agentsUsage)
		os.Exit(1)
	}
	found := thread.Probe(context.Background())
	if asJSON {
		printJSON(found)
		return
	}
	for _, a := range found {
		fmt.Printf("%s %s ready=%t %s\n", a.Kind, a.Version, a.Ready, a.Reason)
	}
}
