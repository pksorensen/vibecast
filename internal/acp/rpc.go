package acp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log"
	"math"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"
)

// JSON-RPC 2.0, one message per line, in both directions.

const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeNoMethod       = -32601
	codeBadParams      = -32602
	codeInternal       = -32603
)

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// peer handles what the other side sends. Calls come one at a time.
type peer interface {
	request(id string, method string, params json.RawMessage, reply func(result any, err *rpcError))
	notification(method string, params json.RawMessage)
}

type conn struct {
	in io.Reader

	mu      sync.Mutex
	out     [][]byte
	wake    *sync.Cond
	busy    bool
	broken  chan struct{} // closed when nothing can be written any more
	next    int
	waiting map[string]func(result json.RawMessage, err *rpcError)
}

// newConn writes in a goroutine of its own, so a client that does not read holds up nothing else.
func newConn(in io.Reader, out io.Writer) *conn {
	c := &conn{in: in, broken: make(chan struct{}), waiting: map[string]func(json.RawMessage, *rpcError){}}
	c.wake = sync.NewCond(&c.mu)
	go func() {
		for {
			c.mu.Lock()
			c.busy = false
			for len(c.out) == 0 {
				c.wake.Wait()
			}
			lines := bytes.Join(c.out, nil)
			c.out, c.busy = nil, true
			c.mu.Unlock()
			if _, err := out.Write(lines); err != nil {
				log.Printf("the client no longer reads: %v", err)
				close(c.broken)
				return
			}
		}
	}()
	return c
}

func (c *conn) send(message map[string]any) {
	message["jsonrpc"] = "2.0"
	var b bytes.Buffer
	e := json.NewEncoder(&b) // ends the message with a line break, and has none inside
	e.SetEscapeHTML(false)
	if err := e.Encode(message); err != nil {
		log.Printf("a message could not be written: %v", err)
		return
	}
	c.mu.Lock()
	c.out = append(c.out, b.Bytes())
	c.mu.Unlock()
	c.wake.Signal()
}

// flush waits for what was sent to be written.
func (c *conn) flush(within time.Duration) {
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		c.mu.Lock()
		done := len(c.out) == 0 && !c.busy
		c.mu.Unlock()
		select {
		case <-c.broken:
			return
		default:
		}
		if done {
			return
		}
	}
}

func (c *conn) notify(method string, params any) {
	c.send(map[string]any{"method": method, "params": params})
}

// call sends a request. The id it returns can be given to forget.
func (c *conn) call(method string, params any, then func(result json.RawMessage, err *rpcError)) string {
	c.mu.Lock()
	c.next++
	id := "vibecast-" + strconv.Itoa(c.next)
	c.waiting[id] = then
	c.mu.Unlock()
	c.send(map[string]any{"id": id, "method": method, "params": params})
	return id
}

// forget ignores the answer to a call.
func (c *conn) forget(id string) {
	c.mu.Lock()
	delete(c.waiting, id)
	c.mu.Unlock()
}

// serve reads until the other side ends the connection.
func (c *conn) serve(p peer) {
	r := bufio.NewReaderSize(c.in, 64*1024)
	for {
		line, err := r.ReadBytes('\n') // a message may be of any length
		if line = bytes.TrimSpace(line); len(line) > 0 {
			c.receive(p, line)
		}
		if err != nil {
			if err != io.EOF {
				log.Printf("reading from the client: %v", err)
			}
			return
		}
	}
}

var nullID = json.RawMessage("null")

func (c *conn) refuse(id json.RawMessage, code int, message string) {
	c.send(map[string]any{"id": id, "error": &rpcError{Code: code, Message: message}})
}

func (c *conn) receive(p peer, line []byte) {
	if !utf8.Valid(line) || !json.Valid(line) { // json.Valid takes any bytes in a string, and we would send them back
		c.refuse(nullID, codeParse, "this is not JSON in UTF-8")
		return
	}
	var m map[string]json.RawMessage // and not a struct, which would take "ID" for "id"
	if line[0] == '[' {
		c.refuse(nullID, codeInvalidRequest, "batches are not supported")
		return
	}
	if json.Unmarshal(line, &m) != nil || m == nil {
		c.refuse(nullID, codeInvalidRequest, "a message is a JSON object")
		return
	}
	id, hasID := m["id"]
	key, ok := idKey(id)
	if hasID && !ok {
		id = nullID
	}
	var method, version string
	_, isCall := m["method"]
	_, isResult := m["result"]
	_, isError := m["error"]
	if !isCall && (isResult || isError) {
		if ok {
			c.answered(key, m["result"], m["error"])
		}
		return // an answer is never answered
	}
	switch {
	case json.Unmarshal(m["jsonrpc"], &version) != nil || version != "2.0":
		if !hasID {
			id = nullID
		}
		c.refuse(id, codeInvalidRequest, `jsonrpc must be "2.0"`)
	case !isCall || json.Unmarshal(m["method"], &method) != nil || bytes.Equal(m["method"], nullID):
		if !hasID {
			id = nullID
		}
		c.refuse(id, codeInvalidRequest, "method must be a string")
	case !hasID:
		p.notification(method, m["params"])
	case !ok:
		c.refuse(nullID, codeInvalidRequest, "id must be a string or a whole number")
	default:
		p.request(key, method, m["params"], func(result any, err *rpcError) {
			if err != nil {
				c.send(map[string]any{"id": id, "error": err})
			} else {
				c.send(map[string]any{"id": id, "result": result})
			}
		})
	}
}

func (c *conn) answered(key string, result, failure json.RawMessage) {
	var id string
	if json.Unmarshal([]byte(key), &id) != nil {
		return // ours are strings
	}
	c.mu.Lock()
	then := c.waiting[id]
	delete(c.waiting, id)
	c.mu.Unlock()
	if then == nil {
		return
	}
	if failure != nil && !bytes.Equal(failure, nullID) {
		err := &rpcError{Code: codeInternal}
		_ = json.Unmarshal(failure, err)
		then(nil, err)
		return
	}
	then(result, nil)
}

// idKey gives an id a form to compare by, in which 1 and "1" differ.
func idKey(id json.RawMessage) (string, bool) {
	if len(id) == 0 {
		return "", false
	}
	var s string
	if id[0] == '"' {
		if json.Unmarshal(id, &s) != nil {
			return "", false
		}
		return strconv.Quote(s), true
	}
	if n, err := strconv.ParseInt(string(id), 10, 64); err == nil {
		return strconv.FormatInt(n, 10), true
	}
	if f, err := strconv.ParseFloat(string(id), 64); err == nil && f == math.Trunc(f) && math.Abs(f) < 1<<53 {
		return strconv.FormatInt(int64(f), 10), true // 1.0 and 1e3 are whole too
	}
	return "", false
}
