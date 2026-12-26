package thread

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// client speaks the worker routes under /api/threads/{id}.
type client struct {
	base, token string
	http        *http.Client
	grace       time.Duration

	mu           sync.Mutex
	refusedSince time.Time
	gone         chan struct{} // closed when the server says this generation is over
	goneOnce     sync.Once
}

type statusError struct {
	code int
	body string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("the server answered %d: %s", e.code, e.body)
}

func newClient(s *Spec, grace time.Duration) *client {
	return &client{
		base:  s.Server + "/api/threads/" + s.ThreadID,
		token: s.Token,
		http:  &http.Client{Timeout: 45 * time.Second},
		grace: grace,
		gone:  make(chan struct{}),
	}
}

func (c *client) superseded() bool {
	select {
	case <-c.gone:
		return true
	default:
		return false
	}
}

func (c *client) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		if len(b) > 200 {
			b = b[:200]
		}
		return &statusError{res.StatusCode, string(b)}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// watch notices that the thread has moved on. 409 says so. A refused token says so too, but a
// server can also refuse for a moment while it restarts.
func (c *client) watch(err error) {
	var s *statusError
	over := false
	c.mu.Lock()
	switch {
	case errors.As(err, &s) && s.code == http.StatusConflict:
		over = true
	case errors.As(err, &s) && (s.code == 401 || s.code == 403 || s.code == 404 || s.code == 410):
		if c.refusedSince.IsZero() {
			c.refusedSince = time.Now()
		}
		over = time.Since(c.refusedSince) >= c.grace
	case err == nil:
		c.refusedSince = time.Time{}
	}
	c.mu.Unlock()
	if over {
		c.goneOnce.Do(func() { close(c.gone) })
	}
}

// inboxItem is a message, an answer or a command.
type inboxItem struct {
	ItemID string `json:"itemId"`
	Kind   string `json:"kind"`

	Text    string `json:"text"`    // message
	Resends int    `json:"resends"` // raised when a person sends an uncertain message again

	RequestID   string          `json:"requestId"` // answer; itemId when absent
	Decision    string          `json:"decision"`
	Reason      string          `json:"reason"`
	Answers     json.RawMessage `json:"answers"`
	RequestKind string          `json:"requestKind"`
	Title       string          `json:"title"`
	Detail      string          `json:"detail"`
	Options     json.RawMessage `json:"options"`

	Type string `json:"type"` // command
}

func (c *client) inbox(ctx context.Context, generation, wait int) ([]inboxItem, error) {
	var out struct {
		Items []inboxItem `json:"items"`
	}
	err := c.call(ctx, "GET", fmt.Sprintf("/inbox?generation=%d&wait=%d", generation, wait), nil, &out)
	c.watch(err)
	return out.Items, err
}

func (c *client) lease(ctx context.Context, generation int, alive bool, since time.Time) error {
	err := c.call(ctx, "POST", "/lease", map[string]any{"generation": generation, "agentAlive": alive, "awakeSince": since}, nil)
	c.watch(err)
	return err
}

type wireEvent struct {
	HostSeq int            `json:"hostSeq"`
	At      time.Time      `json:"at"`
	Type    string         `json:"type"`
	Data    map[string]any `json:"data"`
}

// events returns the highest hostSeq the server has with nothing missing before it.
func (c *client) events(ctx context.Context, generation int, events []wireEvent) (int, error) {
	var out struct {
		HostSeq *int `json:"hostSeq"`
	}
	if err := c.call(ctx, "POST", "/events", map[string]any{"generation": generation, "events": events}, &out); err != nil {
		return 0, err
	}
	if out.HostSeq == nil {
		return 0, errors.New("the answer to /events has no hostSeq")
	}
	return *out.HostSeq, nil
}
