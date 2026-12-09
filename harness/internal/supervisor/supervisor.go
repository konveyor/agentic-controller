// Package supervisor watches a run's tool calls for patterns that mean the
// agent is going in circles, and decides when to steer it and when to stop
// it. It is meant for efficient-tier (small) models, whose failures in
// practice are spirals rather than missing knowledge: re-reading the same
// file until the context overflows, or digging through jars and the Maven
// cache instead of fixing the project (#383).
//
// The package only decides. The person watching the run is the
// supervisor, so while a viewer is attached the harness only passes the
// decision on to them as advice. With nobody watching (an unattended
// pipeline run) the harness acts: a Steer decision becomes an ACP steer
// into the active turn, and a Stop decision cancels the turn so the
// handoff prompt can commit the work. Each rule steers once per key;
// a rule that keeps firing after its steer stops the run. After a Stop,
// every call returns no action.
package supervisor

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
)

// Kind is what the harness should do after a tool call.
type Kind int

const (
	// None: nothing to do.
	None Kind = iota
	// Steer: inject Decision.Message into the active turn.
	Steer
	// Stop: cancel the turn; Decision.Message says why, for the handoff.
	Stop
)

// Decision is the supervisor's verdict on one tool call.
type Decision struct {
	Kind Kind
	// Rule names the rule that fired (repeated-read, repeated-command,
	// dead-end), for logs and termination data.
	Rule string
	// Message is the steer text (Steer) or the reason (Stop).
	Message string
}

// Thresholds. A file is often read in pages, and a build is re-run after
// each fix, so the repetition rules are generous and an edit resets them.
// A dead-end pattern is wrong from the first call but one look can be
// legitimate, so it steers on the second hit.
const (
	readSteerAt    = 6
	readStopAt     = 12
	repeatSteerAt  = 3
	repeatStopAt   = 6
	deadEndSteerAt = 2
	deadEndStopAt  = 10
)

// deadEnd is a family of commands that does not move a migration forward.
type deadEnd struct {
	name    string
	pattern *regexp.Regexp
	hint    string
}

var deadEnds = []deadEnd{
	{
		name:    "jar inspection",
		pattern: regexp.MustCompile(`(?i)\bjavap\b|\bunzip\b|\bjar\s+-?[tx]|\bzipfile\b|\.m2/\S*\.jar\b`),
		hint: "Inspecting jar files and class files is a dead end for this task. To check whether a class or " +
			"API exists, use the references or tools your instructions name; otherwise work from the build's " +
			"error messages. Go back to editing the project.",
	},
	{
		name:    "Maven cache",
		pattern: regexp.MustCompile(`\.m2/repository|\bmvn\b[^|;&]*\s(-X|--debug)\b`),
		hint: "The Maven cache and the build tool's internals are not what needs fixing. Fix the project's own " +
			"files (pom.xml, sources, configuration) based on the build's error messages.",
	},
	{
		name:    "network fetch",
		pattern: regexp.MustCompile(`(?i)\b(curl|wget)\b`),
		hint:    "Fetching from the network is not part of this task. Work from the repository and your instructions.",
	},
}

// shellEdit matches shell commands that change files, so a re-run after
// one is not counted as a repeat. A false match only resets counts.
var shellEdit = regexp.MustCompile(`\bsed\s+(-[a-zA-Z]*\s+)*-i|(^|[^0-9&])>{1,2}\s*[^&\s/]|\btee\b|\bpatch\b|` +
	`\bgit\s+(apply|checkout|commit|restore|mv|rm)\b|\b(mv|cp|rm)\s|\bperl\s+-[a-zA-Z]*i`)

// Supervisor holds the counts for one run. Safe for concurrent use.
type Supervisor struct {
	mu       sync.Mutex
	reads    map[string]int // path -> reads since its last edit
	commands map[string]int // tool input -> runs since the last edit
	deadEnds map[string]int // dead-end name -> hits, never reset
	steered  map[string]bool
	stopped  bool
}

// New returns a supervisor for one run.
func New() *Supervisor {
	return &Supervisor{
		reads:    map[string]int{},
		commands: map[string]int{},
		deadEnds: map[string]int{},
		steered:  map[string]bool{},
	}
}

// call is the part of a tool call's input the rules look at.
type call struct {
	FilePath, Path, Command string
	// Writes is set when the input carries new file content (a write or
	// an edit tool).
	Writes bool
}

func parse(title string, rawInput json.RawMessage) call {
	var in struct {
		FilePath  string  `json:"file_path"`
		Path      string  `json:"path"`
		Command   string  `json:"command"`
		Content   *string `json:"content"`
		NewString *string `json:"new_string"`
	}
	_ = json.Unmarshal(rawInput, &in)
	c := call{FilePath: in.FilePath, Path: in.Path, Command: in.Command, Writes: in.Content != nil || in.NewString != nil}
	if c.Command == "" && c.FilePath == "" && c.Path == "" {
		// No structured input: judge the title, which for a shell call is
		// the command itself.
		c.Command = title
	}
	return c
}

// Observe records one tool call and returns what to do about it.
func (s *Supervisor) Observe(title string, rawInput json.RawMessage) Decision {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return Decision{}
	}
	c := parse(title, rawInput)
	lower := strings.ToLower(title)

	// An edit changes what a re-read or a re-run would show.
	if c.FilePath != "" && (c.Writes || strings.HasPrefix(lower, "edit") || strings.HasPrefix(lower, "write")) {
		delete(s.reads, c.FilePath)
		clear(s.commands)
		return Decision{}
	}
	isRead := c.FilePath != "" && strings.HasPrefix(lower, "read")
	if c.Command != "" && shellEdit.MatchString(c.Command) {
		// The file it changed is unknown: forget every count of repeats.
		clear(s.reads)
		clear(s.commands)
	}

	var out Decision
	escalate := func(d Decision) {
		if d.Kind > out.Kind {
			out = d
		}
	}

	if isRead {
		s.reads[c.FilePath]++
		n := s.reads[c.FilePath]
		escalate(s.rule("repeated-read", c.FilePath, n, readSteerAt, readStopAt,
			fmt.Sprintf("You have read %s %d times without changing it. Its content has not changed: work from "+
				"what you already read, or extract just the part you need with one targeted command, then move on.",
				c.FilePath, n),
			fmt.Sprintf("read %s %d times without changing it", c.FilePath, n)))
	}

	if key := title + "\x00" + string(rawInput); !isRead && (len(rawInput) > 0 || c.Command != "") {
		s.commands[key]++
		n := s.commands[key]
		what := c.Command
		if what == "" {
			what = title
		}
		escalate(s.rule("repeated-command", key, n, repeatSteerAt, repeatStopAt,
			fmt.Sprintf("You have run the same call %d times with nothing changed in between (%s). Repeating it "+
				"will give the same result: change approach.", n, abbreviate(what)),
			fmt.Sprintf("ran the same call %d times with nothing changed in between: %s", n, abbreviate(what))))
	}

	target := c.Command + " " + c.FilePath + " " + c.Path
	for _, d := range deadEnds {
		if !d.pattern.MatchString(target) {
			continue
		}
		s.deadEnds[d.name]++
		n := s.deadEnds[d.name]
		escalate(s.rule("dead-end", d.name, n, deadEndSteerAt, deadEndStopAt, d.hint,
			fmt.Sprintf("%d calls into a dead end (%s) after being told to stop", n, d.name)))
	}

	if out.Kind == Stop {
		s.stopped = true
	}
	return out
}

// rule turns a count into a decision: Steer the first time the count
// reaches steerAt for this key, Stop once it reaches stopAt.
func (s *Supervisor) rule(name, key string, n, steerAt, stopAt int, steer, stop string) Decision {
	switch {
	case n >= stopAt:
		return Decision{Kind: Stop, Rule: name, Message: stop}
	case n >= steerAt && !s.steered[name+"\x00"+key]:
		s.steered[name+"\x00"+key] = true
		return Decision{Kind: Steer, Rule: name, Message: steer}
	default:
		return Decision{}
	}
}

func abbreviate(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 80 {
		return string(r[:77]) + "..."
	}
	return s
}
