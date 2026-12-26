package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/pksorensen/vibecast/internal/util"
)

// Hooks and the worker only meet on disk. A hook appends its payload to the spool and syncs it;
// the worker reads the spool when it can. A request is a file that the hook waits by, so it can
// be answered by a worker that was not running when the question was asked.

type spoolRecord struct {
	At      time.Time       `json:"at"`
	Request *Request        `json:"request,omitempty"`
	Raw     json.RawMessage `json:"raw"`
}

// AppendLine adds one line to an append-only file and syncs it. A line that was cut off by a
// crash is closed first, so it never merges with this one.
func AppendLine(path string, line []byte) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if n := st.Size(); n > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, n-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

// WriteFile replaces a file as a whole, or not at all.
func WriteFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	err = errors.Join(err, f.Sync(), f.Close())
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

func WriteJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFile(path, b)
}

func ReadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// RunHook records one hook payload and, when it asks a person something, waits for the answer
// for up to limit. Without an answer it prints nothing: that is no decision, never an approval.
func RunHook(a ThreadAdapter, spool, requests string, generation int, limit time.Duration, in io.Reader, out io.Writer) error {
	raw, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	if !json.Valid(raw) {
		return errors.New("the hook payload is not JSON")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return err
	}
	rec := spoolRecord{At: time.Now().UTC(), Raw: compact.Bytes()}
	req := a.HookRequest(raw)
	if req != nil {
		req.ID = "req_" + strings.ReplaceAll(util.GenerateUUIDv4(), "-", "")
		req.Generation = generation
		req.OpenedAt = rec.At
		req.Hook = FindProcess(os.Getpid())
		if err := WriteJSON(requestFile(requests, req.ID, ""), req); err != nil {
			return err
		}
		rec.Request = req
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := AppendLine(spool, line); err != nil {
		return err
	}
	if req == nil {
		return nil
	}
	for end := time.Now().Add(limit); ; time.Sleep(150 * time.Millisecond) {
		answer, closed, err := takeAnswer(requests, req.ID, time.Now().After(end))
		if err != nil || closed {
			return err
		}
		if answer == nil {
			continue
		}
		reply, err := a.HookAnswer(raw, *answer)
		if err != nil {
			return err
		}
		_, err = out.Write(reply)
		return err
	}
}

// ── Request files ────────────────────────────────────────────────────────────

// How a request ended for the hook that waited by it.
const (
	ClosedWeb      = "web"
	ClosedTerminal = "terminal"
	ClosedExpired  = "expired"
)

type requestEnd struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

func requestFile(dir, id, what string) string { return filepath.Join(dir, id+what+".json") }

func ReadRequest(dir, id string) (*Request, error) {
	var r Request
	if id == "" || strings.ContainsAny(id, "/.") {
		return nil, fmt.Errorf("bad request id %q", id)
	}
	return &r, ReadJSON(requestFile(dir, id, ""), &r)
}

// RequestEnd returns how the request was closed, or "" while its hook may still answer.
func RequestEnd(dir, id string) string {
	var e requestEnd
	_ = ReadJSON(requestFile(dir, id, ".end"), &e)
	return e.By
}

// lockRequest settles races between an answer, the hook's deadline and a closed terminal.
func lockRequest(dir, id string) (func(), error) {
	f, err := os.OpenFile(requestFile(dir, id, ""), os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

func takeAnswer(dir, id string, expired bool) (*Answer, bool, error) {
	unlock, err := lockRequest(dir, id)
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	if RequestEnd(dir, id) != "" {
		return nil, true, nil
	}
	var a Answer
	err = ReadJSON(requestFile(dir, id, ".answer"), &a)
	switch {
	case err == nil:
		return &a, false, WriteJSON(requestFile(dir, id, ".end"), requestEnd{ClosedWeb, time.Now().UTC()})
	case !os.IsNotExist(err):
		return nil, false, err
	case expired:
		return nil, true, WriteJSON(requestFile(dir, id, ".end"), requestEnd{ClosedExpired, time.Now().UTC()})
	}
	return nil, false, nil
}

// CloseRequest ends a request whose hook is gone or must give up. It returns how the request
// ended, which is not `by` when the hook was faster.
func CloseRequest(dir, id, by string) (string, error) {
	unlock, err := lockRequest(dir, id)
	if err != nil {
		return "", err
	}
	defer unlock()
	if end := RequestEnd(dir, id); end != "" {
		return end, nil
	}
	return by, WriteJSON(requestFile(dir, id, ".end"), requestEnd{by, time.Now().UTC()})
}

// giveAnswer leaves the answer for the hook. ErrNotNow when nobody waits for it any more.
func giveAnswer(dir, id string, a Answer) error {
	r, err := ReadRequest(dir, id)
	if err != nil {
		return ErrNotNow
	}
	unlock, err := lockRequest(dir, id)
	if err != nil {
		return err
	}
	defer unlock()
	if RequestEnd(dir, id) != "" || !r.Hook.Alive() {
		return ErrNotNow
	}
	return WriteJSON(requestFile(dir, id, ".answer"), a)
}
