package agent

import (
	"encoding/json"
	"errors"
	"strings"
)

// Question is one entry of Request.Options when the agent asks something.
type Question struct {
	Question    string `json:"question"`
	Header      string `json:"header,omitempty"`
	MultiSelect bool   `json:"multiSelect,omitempty"`
	Options     []struct {
		Label       string `json:"label"`
		Description string `json:"description,omitempty"`
	} `json:"options"`
}

// Check makes sure an answer fits its request, and turns the answers to a question into one
// shape: question text to answer text. They may come as such an object, or as a list in the
// order of the questions; each answer is a text or a list of texts.
func (a Answer) Check(r *Request) (Answer, error) {
	if r.Kind == "permission" {
		if a.Decision != "allow" && a.Decision != "deny" {
			return a, errors.New("a permission is answered with allow or deny")
		}
		a.Answers = nil
		return a, nil
	}
	if a.Decision == "deny" {
		a.Answers = nil
		return a, nil
	}
	var qs []Question
	if err := json.Unmarshal(r.Options, &qs); err != nil {
		return a, err
	}
	var byText map[string]json.RawMessage
	var inOrder []json.RawMessage
	if json.Unmarshal(a.Answers, &byText) != nil && json.Unmarshal(a.Answers, &inOrder) != nil {
		return a, errors.New("answers must be an object or a list")
	}
	out := map[string]string{}
	for i, q := range qs {
		raw := byText[q.Question]
		if raw == nil && i < len(inOrder) {
			raw = inOrder[i]
		}
		var one string
		var many []string
		if json.Unmarshal(raw, &one) != nil {
			if json.Unmarshal(raw, &many) != nil {
				return a, errors.New("there is no answer to: " + q.Question)
			}
			one = strings.Join(many, ", ")
		}
		if strings.TrimSpace(one) == "" {
			return a, errors.New("there is no answer to: " + q.Question)
		}
		out[q.Question] = one
	}
	var err error
	a.Decision = "allow"
	a.Answers, err = json.Marshal(out)
	return a, err
}
