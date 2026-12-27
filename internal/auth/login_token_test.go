package auth

import (
	"net/http"
	"testing"
	"time"

	"github.com/pksorensen/vibecast/internal/types"
	"github.com/pksorensen/vibecast/internal/util"
)

func TestLivesCallsFallBackToSavedLogin(t *testing.T) {
	t.Setenv("VIBECAST_HOME", t.TempDir())
	t.Setenv("AGENTICS_TOKEN", "")
	header := func() string {
		req, _ := http.NewRequest("POST", "https://example.test/api/lives/metadata", nil)
		util.ApplyAgenticsToken(req)
		return req.Header.Get("Authorization")
	}

	if got := header(); got != "" {
		t.Fatalf("not signed in: got %q", got)
	}
	if err := SaveAuth(&types.AuthData{AccessToken: "login", ExpiresAt: time.Now().Unix() + 600}); err != nil {
		t.Fatal(err)
	}
	if got := header(); got != "Bearer login" {
		t.Fatalf("signed in: got %q", got)
	}
	t.Setenv("AGENTICS_TOKEN", "rnt_x")
	if got := header(); got != "Bearer rnt_x" {
		t.Fatalf("a runner job uses the runner's token: got %q", got)
	}
}
