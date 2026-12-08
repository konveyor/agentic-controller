package redaction

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// Marker replaces every redacted secret.
const Marker = "[redacted]"

// Redactor masks a known set of secrets in streamed output: the recorded
// container log and every recorded transcript frame (ADR 0024 §9).
//
// It is built for the hot path of a recorded run. The replacer is built
// once per change to the secret set, not per call, and is read without a
// lock, so redaction never contends with the harness adding a secret it
// learned later (proxy credentials, Maven settings).
//
// It is line-preserving: a secret that spans lines is registered line by
// line, so a pattern never contains a newline and neither does the
// marker. A redacted log has exactly the lines of its source, which is
// what lets a reader cross from the live pod log to the recorded copy by
// line count without omitting or repeating one.
type Redactor struct {
	mu      sync.Mutex
	secrets []string
	rep     atomic.Pointer[strings.Replacer]
}

// New returns a redactor for secrets. Empty values are ignored.
func New(secrets ...string) *Redactor {
	r := &Redactor{}
	r.Add(secrets...)
	return r
}

// Add registers more secrets. A multi-line secret is registered line by
// line, plus its JSON-escaped form (how it appears inside an ACP frame).
func (r *Redactor) Add(secrets ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := false
	add := func(v string) {
		if v == "" || slices.Contains(r.secrets, v) {
			return
		}
		r.secrets = append(r.secrets, v)
		changed = true
	}
	for _, s := range secrets {
		if s == "" {
			continue
		}
		if !strings.Contains(s, "\n") {
			add(s)
		} else {
			for _, line := range strings.Split(s, "\n") {
				// A line of a multi-line secret is masked only when it
				// could be a secret on its own: "{", "}" or a short PEM
				// tail from a JSON or PEM credential would otherwise mask
				// every brace in every frame and wreck the transcript.
				line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
				if len(line) >= MinSecretLen {
					add(line)
				}
			}
		}
		if esc := jsonEscaped(s); esc != s {
			add(esc)
		}
	}
	if !changed {
		return
	}
	// Longest first, so a secret that contains another is masked whole.
	slices.SortFunc(r.secrets, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(r.secrets))
	for _, s := range r.secrets {
		pairs = append(pairs, s, Marker)
	}
	r.rep.Store(strings.NewReplacer(pairs...))
}

// jsonEscaped is s as it appears between the quotes of a JSON string.
func jsonEscaped(s string) string {
	b, err := json.Marshal(s)
	if err != nil || len(b) < 2 {
		return s
	}
	return string(b[1 : len(b)-1])
}

// String redacts s.
func (r *Redactor) String(s string) string {
	if r == nil {
		return s
	}
	rep := r.rep.Load()
	if rep == nil {
		return s
	}
	return rep.Replace(s)
}

// Bytes redacts b. It returns b itself when nothing matched.
func (r *Redactor) Bytes(b []byte) []byte {
	if r == nil || r.rep.Load() == nil {
		return b
	}
	s := string(b)
	out := r.String(s)
	if out == s {
		return b
	}
	return []byte(out)
}

// Frame redacts one JSON frame. A replacement inside a JSON string keeps
// the frame valid; if it ever would not (a secret straddling an escape
// sequence), the redacted text is recorded as a JSON string instead, so
// a transcript line is always valid JSON and never carries the secret.
func (r *Redactor) Frame(frame []byte) []byte {
	if len(frame) == 0 {
		return frame
	}
	out := r.Bytes(frame)
	if len(out) == len(frame) && &out[0] == &frame[0] {
		return frame
	}
	if json.Valid(out) {
		return out
	}
	quoted, _ := json.Marshal(string(out))
	return quoted
}
