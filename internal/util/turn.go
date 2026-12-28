package util

import "os"

// EndsWithTurn reports whether this job is one turn of a longer conversation. It then ends
// when the agent stops, instead of when the agent calls stop_broadcast.
func EndsWithTurn() bool {
	return os.Getenv("AGENTICS_JOB_MODE") == "1" && os.Getenv("AGENTICS_END_WITH_TURN") == "1"
}
