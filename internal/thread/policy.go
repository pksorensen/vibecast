package thread

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
)

// remoteAllowed says whether this machine takes input from the platform right now. The runner
// stops claiming when its policy file says `"remote": false`; a worker that already runs has to
// see it for itself. A file that is missing or cannot be read allows nothing, as in the runner.
func (w *worker) remoteAllowed() bool {
	if w.spec.PolicyFile == "" {
		return true
	}
	var p struct{ Remote *bool }
	b, err := os.ReadFile(w.spec.PolicyFile)
	if err == nil {
		err = json.Unmarshal(plainJSON(b), &p)
	}
	allowed := err == nil && (p.Remote == nil || *p.Remote)
	if refused := !allowed; refused != w.refusing {
		w.refusing = refused
		if refused {
			log.Printf("the policy file allows no input from the platform (%v)", err)
		} else {
			log.Print("the policy file allows input from the platform again")
		}
	}
	return allowed
}

// plainJSON removes comments and trailing commas, which the runner accepts in the same file.
func plainJSON(b []byte) []byte {
	var out []byte
	comma := -1 // a comma in out with nothing but space after it
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case c == '"':
			start := i
			for i++; i < len(b) && b[i] != '"'; i++ {
				if b[i] == '\\' {
					i++
				}
			}
			out, comma = append(out, b[start:min(i+1, len(b))]...), -1
		case c == '/' && i+1 < len(b) && b[i+1] == '/':
			for i < len(b) && b[i] != '\n' {
				i++
			}
			out = append(out, '\n')
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			end := bytes.Index(b[i+2:], []byte("*/"))
			if end < 0 {
				return out // not closed, so not valid
			}
			i += 2 + end + 1
			out = append(out, ' ')
		default:
			if (c == '}' || c == ']') && comma >= 0 {
				out[comma] = ' '
			}
			if c == ',' {
				comma = len(out)
			} else if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
				comma = -1
			}
			out = append(out, c)
		}
	}
	return out
}
