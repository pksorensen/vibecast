package thread

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// platform stands in for the worker routes of www-site. It is strict where the contract is: an
// item is repeated until its receipt, an old generation gets 409 and its events change nothing.
type platform struct {
	t   *testing.T
	srv *httptest.Server

	patience time.Duration // how long to wait for something to happen

	mu         sync.Mutex
	generation int
	items      []map[string]any
	states     map[string]string // message id -> state
	history    map[string][]string
	acks       map[string]string
	hostSeq    map[int]int
	events     []recorded
	leases     []bool
	down       bool
	loseAcks   int // answer 500 to this many /events that were stored
}

type recorded struct {
	Generation int
	Late       bool
	wireEvent
}

const testToken = "tok_secret_0123456789"

func newPlatform(t *testing.T) *platform {
	p := &platform{t: t, patience: 2 * time.Minute, generation: 1, states: map[string]string{}, history: map[string][]string{}, acks: map[string]string{}, hostSeq: map[int]int{}}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *platform) serve(rw http.ResponseWriter, r *http.Request) {
	reply := func(code int, v any) {
		rw.WriteHeader(code)
		json.NewEncoder(rw).Encode(v)
	}
	p.mu.Lock()
	down, generation := p.down, p.generation
	p.mu.Unlock()
	if down {
		reply(503, "down")
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	own, err := strconv.Atoi(strings.TrimPrefix(token, testToken+"_"))
	if err != nil || own > generation {
		reply(401, "token")
		return
	}
	route := r.URL.Path[strings.LastIndex(r.URL.Path, "/"):]
	switch route {
	case "/inbox":
		if g, _ := strconv.Atoi(r.URL.Query().Get("generation")); g != own || own != generation {
			reply(409, "generation")
			return
		}
		wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
		for end := time.Now().Add(time.Duration(min(wait, 2)) * time.Second); ; time.Sleep(20 * time.Millisecond) {
			p.mu.Lock()
			items := append([]map[string]any{}, p.items...)
			p.mu.Unlock()
			if len(items) > 0 || time.Now().After(end) || r.Context().Err() != nil {
				reply(200, map[string]any{"items": items})
				return
			}
		}
	case "/events":
		var in struct {
			Generation int
			Events     []wireEvent
		}
		json.NewDecoder(r.Body).Decode(&in)
		if in.Generation != own {
			reply(409, "generation")
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, e := range in.Events {
			if e.HostSeq == p.hostSeq[in.Generation]+1 {
				p.hostSeq[in.Generation]++
				p.record(recorded{in.Generation, in.Generation != p.generation, e})
			}
		}
		if p.loseAcks > 0 {
			p.loseAcks--
			reply(500, "lost")
			return
		}
		reply(200, map[string]any{"hostSeq": p.hostSeq[in.Generation]})
	case "/lease":
		var in struct {
			Generation int
			AgentAlive bool
		}
		json.NewDecoder(r.Body).Decode(&in)
		if in.Generation != own || own != generation {
			reply(409, "generation")
			return
		}
		p.mu.Lock()
		p.leases = append(p.leases, in.AgentAlive)
		p.mu.Unlock()
		reply(200, map[string]any{})
	default:
		reply(404, route)
	}
}

func (p *platform) record(e recorded) {
	p.events = append(p.events, e)
	if e.Late {
		return
	}
	drop := func(id any) {
		for i, it := range p.items {
			if it["itemId"] == id {
				p.items = append(p.items[:i:i], p.items[i+1:]...)
				return
			}
		}
	}
	if state, ok := strings.CutPrefix(e.Type, "message."); ok {
		id := e.Data["messageId"].(string)
		p.states[id] = state
		p.history[id] = append(p.history[id], state)
		if state != "submitted" {
			drop(id) // an uncertain message waits for a person, outside the inbox
		}
	}
	if e.Type == "inbox.ack" {
		id := e.Data["itemId"].(string)
		p.acks[id] = e.Data["result"].(string)
		drop(id)
	}
}

func (p *platform) ack(id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.acks[id]
}

func (p *platform) push(item map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.items = append(p.items, item)
}

func (p *platform) say(id, text string) {
	p.push(map[string]any{"itemId": id, "kind": "message", "text": text})
}

func (p *platform) command(id, kind string) {
	p.push(map[string]any{"itemId": id, "kind": "command", "type": kind})
}

func (p *platform) set(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

func (p *platform) state(id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.states[id]
}

func (p *platform) all(kind string) []recorded {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []recorded
	for _, e := range p.events {
		if e.Type == kind || kind == "" {
			out = append(out, e)
		}
	}
	return out
}

func (p *platform) dump() string {
	var b strings.Builder
	for _, e := range p.all("") {
		d, _ := json.Marshal(e.Data)
		if len(d) > 200 {
			d = d[:200]
		}
		fmt.Fprintf(&b, "  g%d #%d late=%t %s %s\n", e.Generation, e.HostSeq, e.Late, e.Type, d)
	}
	return b.String()
}

// until waits for something to become true, and shows the log when it does not.
func (p *platform) until(what string, f func() bool) {
	p.t.Helper()
	for end := time.Now().Add(p.patience); !f(); time.Sleep(25 * time.Millisecond) {
		if time.Now().After(end) {
			p.t.Fatalf("waited in vain for %s\n%s", what, p.dump())
		}
	}
}

func (p *platform) untilState(id, state string) {
	p.t.Helper()
	p.until(id+" to be "+state, func() bool { return p.state(id) == state })
}

// untilEvent waits for the nth event of a kind.
func (p *platform) untilEvent(kind string, n int) recorded {
	p.t.Helper()
	p.until(fmt.Sprintf("%s number %d", kind, n), func() bool { return len(p.all(kind)) >= n })
	return p.all(kind)[n-1]
}

func (p *platform) untilText(part string) {
	p.t.Helper()
	p.until("the agent to say "+part, func() bool {
		for _, e := range p.all("output.text") {
			if strings.Contains(e.Data["text"].(string), part) {
				return true
			}
		}
		return false
	})
}
