package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func answer(text string) string {
	return `{"type":"assistant","message":{"content":[{"type":"text","text":"` + text + `"}]}}` + "\n"
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func TestResumedTranscriptGivesOnlyNewLines(t *testing.T) {
	t.Setenv("VIBECAST_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "t.jsonl")
	appendTo(t, path, answer("old"))
	skipEarlierTranscript("job2", path)
	appendTo(t, path, answer("new"))
	skipEarlierTranscript("job2", path) // a second start in the same job moves nothing
	if got := readTranscriptIncrement("job2", path); len(got) != 1 || extractAssistantText(got) != "new" {
		t.Fatalf("got %v", got)
	}
}

func TestTranscriptReadsPastALongLineAndWaitsForAHalfOne(t *testing.T) {
	t.Setenv("VIBECAST_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "t.jsonl")
	whole := answer("after")
	appendTo(t, path, answer(strings.Repeat("x", 600*1024))+whole[:20])
	if got := readTranscriptIncrement("s", path); len(got) != 1 {
		t.Fatalf("long line: got %d lines", len(got))
	}
	appendTo(t, path, whole[20:])
	if got := readTranscriptIncrement("s", path); len(got) != 1 || extractAssistantText(got) != "after" {
		t.Fatalf("half line: got %v", got)
	}
	if got := readTranscriptIncrement("s", path); len(got) != 0 {
		t.Fatalf("read twice: %v", got)
	}
}
