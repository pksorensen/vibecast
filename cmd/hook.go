package cmd

import (
	"context"
	"os"

	"github.com/pksorensen/vibecast/internal/hooks"
	"github.com/pksorensen/vibecast/internal/telemetry"
)

// RunHook handles the "vibecast hook" subcommand.
func RunHook() {
	// An agent in a thread has hooks of its own. If the user has vibecast's plugin installed too,
	// it must not treat the thread as a broadcast or a job.
	if os.Getenv("VIBECAST_THREAD_ID") != "" {
		return
	}
	otelShutdown, _ := telemetry.InitOTEL(context.Background())
	defer otelShutdown()
	hooks.HandleHookCommand(os.Args[2:])
}
