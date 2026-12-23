package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// verifyBranch is the branch the fixtures push: the harness verifies the
// tip of the branch being pushed, not HEAD.
const verifyBranch = "migration-target"

// planFromSkill is the Verification section as the plan skill specifies it
// (catalog/skills/plan/SKILL.md).
//
// It used to say "and as a real plan writes it". That second half was the
// assumption #336 measured and disproved: the plan agent on the run that
// motivated #300 wrote the same commands inside a fenced block with prose
// around them, which this parser cannot read at all. See planFromRealRun —
// the skill specifies this form, but nothing makes a plan use it.
const planFromSkill = `# Migration Plan

## Summary
- Files affected: 20

## Steps

### Step 1: migrate useQuery
- Phase: queries
- File: client/src/queries/applications.ts

## Verification
- Build: npm run build -w client
- Test: npm run test -w client
- Blackbox: start the app with npm run start:dev and check the applications table loads

## Notes
Nothing special.
`

// planFromRealRun is the Verification section the plan agent actually wrote
// on workflow run `ui-5nlrx`, from `ibolton336/tackle2-ui@f31caea66` — the
// tree that reported "Build: passed, remaining errors: none" while `tsc`
// failed with 45 errors, the artefact #300 was filed for. Reproduced
// verbatim from the measurement in #336, because an invented fixture is what
// let this shape through: every command it names is inside a fenced block
// that is dropped before parsing, and the one line that survives is English.
const planFromRealRun = "# Migration Plan\n" + `
## Verification

Run from the repository root:

` + "```bash" + `
npm ci
npm run build -w common
npm run tsc -w client
npm run lint -w client
npm run format:check
npm run test -w client -- --maxWorkers=2
` + "```" + `

` + "`tsc`" + ` is the authoritative check: it is the only one of these that sees the whole type graph.

**Runtime verification**: ` + realRunProse + `
`

// realRunProse is the prose value that, before #336, reached `/bin/sh -c`
// and recorded `/bin/sh: skipped: command not found` as this tree's
// measured verification result.
const realRunProse = "skipped — this migration changes only the query library API surface, " +
	"not application behavior. The type system enforces correctness."

// planFromRealRunBareSkip is planFromRealRun with that prose shortened to
// the bare word `verifyEmptyValues` already covered — the one-word edit
// that, in #336's measurement, turned the verdict from a bogus `failed` into
// a `notRun` which never fails a stage, leaving the original false green
// intact. The fence is unchanged, so this must verdict the same way as the
// line it came from.
var planFromRealRunBareSkip = strings.Replace(planFromRealRun, realRunProse, "skipped", 1)

// writePlan builds a workspace the harness will verify: a git repository on
// verifyBranch whose committed tree holds the plan, so the working tree is
// the commit being pushed. The tests that care about the commit check
// deliberately break one of those properties.
func writePlan(t *testing.T, content string) (string, *gogit.Repository) {
	t.Helper()
	dir := t.TempDir()
	repo, err := gogit.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("git init: %v", err)
	}
	commitPlan(t, dir, repo, content)
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if err := wt.Checkout(&gogit.CheckoutOptions{Branch: plumbing.NewBranchReferenceName(verifyBranch), Create: true}); err != nil {
		t.Fatalf("checkout %s: %v", verifyBranch, err)
	}
	return dir, repo
}

// commitPlan writes docs/plan.md and commits it.
func commitPlan(t *testing.T, dir string, repo *gogit.Repository, content string) plumbing.Hash {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
		t.Fatalf("mkdir docs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, planPath), []byte(content), 0o644); err != nil {
		t.Fatalf("write plan: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if _, err := wt.Add(planPath); err != nil {
		t.Fatalf("git add: %v", err)
	}
	sha, err := wt.Commit("plan", &gogit.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
	})
	if err != nil {
		t.Fatalf("git commit: %v", err)
	}
	return sha
}

// runPlan is runPlanVerification over a fixture built by writePlan, with the
// default pass budget.
func runPlan(ctx context.Context, dir string, repo *gogit.Repository, timeout time.Duration, red *redactor) *verification {
	return runPlanVerification(ctx, repo, dir, verifyBranch, timeout, 0, red)
}

// runPlanBudget is runPlan with an explicit budget for the whole pass.
func runPlanBudget(ctx context.Context, dir string, repo *gogit.Repository, timeout, total time.Duration, red *redactor) *verification {
	return runPlanVerification(ctx, repo, dir, verifyBranch, timeout, total, red)
}

func TestParsePlanVerification(t *testing.T) {
	cases := []struct {
		name          string
		content       string
		wantFound     bool
		wantTruncated bool
		// wantFence is the opening fence line the parser must report for
		// a section whose content sat inside a fenced block.
		wantFence string
		wantSteps []planStep
	}{
		{
			name:      "the plan skill's own Verification section",
			content:   planFromSkill,
			wantFound: true,
			wantSteps: []planStep{
				{Label: "Build", Command: "npm run build -w client"},
				{Label: "Test", Command: "npm run test -w client"},
				{Label: "Blackbox", Skip: "manual steps, not a command the harness can run or score"},
			},
		},
		{
			// #300's whole point: no section must not render as a pass.
			name:      "no Verification section at all",
			content:   "# Plan\n\n## Steps\n\n### Step 1\n- File: a.java\n",
			wantFound: false,
		},
		{
			name:      "a Verification heading with nothing under it",
			content:   "## Verification\n\n## Notes\nnone\n",
			wantFound: true,
		},
		{
			name:      "bold and backticked items are read as commands",
			content:   "## Verification\n* **Build**: `mvn -q clean compile`\n- *Test*: `mvn test`\n",
			wantFound: true,
			wantSteps: []planStep{
				{Label: "Build", Command: "mvn -q clean compile"},
				{Label: "Test", Command: "mvn test"},
			},
		},
		{
			// A local-model run's plan: the colon inside the bold, a code
			// span followed by a remark, and a bold-colon `none`. Each value
			// used to reach `sh -c` with its Markdown attached.
			name: "bold-colon labels and remarks after a code span",
			content: "## Verification\n- **Build:** `mvn clean package`\n" +
				"- **Test:** `mvn test` (if tests exist).\n- **Lint:** none\n",
			wantFound: true,
			wantSteps: []planStep{
				{Label: "Build", Command: "mvn clean package"},
				{Label: "Test", Command: "mvn test", Remark: "(if tests exist)"},
				{Label: "Lint", Skip: "the plan names no command here"},
			},
		},
		{
			// The plan skill's template is literally `<build command, …>`;
			// handing that to a shell would invent a failure.
			name:      "unfilled template placeholders are skipped, not run",
			content:   "## Verification\n- Build: <build command, e.g. mvn clean compile>\n- Test: none\n",
			wantFound: true,
			wantSteps: []planStep{
				{Label: "Build", Skip: "unfilled placeholder in the plan, not a command"},
				{Label: "Test", Skip: "the plan names no command here"},
			},
		},
		{
			name:      "a deeper heading stays inside the section",
			content:   "## Verification\n- Build: make\n### Extra\n- Test: make test\n## Notes\n- Build: never\n",
			wantFound: true,
			wantSteps: []planStep{
				{Label: "Build", Command: "make"},
				{Label: "Test", Command: "make test"},
			},
		},
		{
			// handoffProse drops fences first, so a plan quoting the
			// template back cannot supply commands it never meant. The
			// block is reported, but a section that also names a real
			// command is measured on that command.
			name:      "a fenced template excerpt supplies nothing",
			content:   "## Verification\n- Build: make\n\n```markdown\n## Verification\n- Build: <build command>\n```\n",
			wantFound: true,
			wantFence: "```markdown",
			wantSteps: []planStep{{Label: "Build", Command: "make"}},
		},
		{
			// #336. The plan agent's own output on the run that motivated
			// #300: six commands in a fence, and one bold prose line. The
			// commands are dropped before parsing, and the prose line must
			// not take their place — it used to be handed to `sh -c`,
			// which exited 127 on the word `skipped`.
			name:      "the Verification section a real plan wrote",
			content:   planFromRealRun,
			wantFound: true,
			wantFence: "```bash",
			wantSteps: []planStep{
				{Label: "Runtime verification", Skip: `the plan says "skipped" here, not a command`},
			},
		},
		{
			// The same plan with the prose cut to the bare word: a
			// different skip reason, the same fence, and so the same
			// verdict. One word of prose must not be the difference.
			name:      "the same plan with its prose cut to the bare word",
			content:   planFromRealRunBareSkip,
			wantFound: true,
			wantFence: "```bash",
			wantSteps: []planStep{
				{Label: "Runtime verification", Skip: "the plan names no command here"},
			},
		},
		{
			// A fence is not what makes a value prose: the sentence is.
			// `- Runtime: not needed — the types enforce it.` is 44 runes,
			// well under verifyCommandMaxLen, and is not a command.
			name:      "a short sentence is prose, not a command",
			content:   "## Verification\n- Runtime: not needed — the types enforce it.\n- Build: make\n",
			wantFound: true,
			wantSteps: []planStep{
				{Label: "Runtime", Skip: "prose, not a command (reads as a sentence)"},
				{Label: "Build", Command: "make"},
			},
		},
		{
			// A fenced block nested under a prose line is part of those
			// manual steps, not an unreadable automated check: the plan
			// skill asks for Blackbox as steps to run by hand, and a model
			// that illustrates one with a snippet has still written a
			// manual-only section. Reporting the fence here made such a
			// section `incomplete` and failed the stage under enforcement
			// for containing a code block.
			name: "a fence nested under Blackbox belongs to its manual steps",
			content: "## Verification\n- Blackbox: start the app and check the page\n" +
				"  ```bash\n  npm start\n  ```\n- Test: none\n",
			wantFound: true,
			wantSteps: []planStep{
				{Label: "Blackbox", Skip: "manual steps, not a command the harness can run or score"},
				{Label: "Test", Skip: "the plan names no command here"},
			},
		},
		{
			// A fence at the section's own indentation is the section's,
			// whatever list sits above it.
			name: "a fence beside the list is the section's own",
			content: "## Verification\n- Blackbox: start the app\n" +
				"```bash\nnpm run tsc -w client\n```\n",
			wantFound: true,
			wantFence: "```bash",
			wantSteps: []planStep{
				{Label: "Blackbox", Skip: "manual steps, not a command the harness can run or score"},
			},
		},
		{
			// Punctuation inside a quoted argument is a string passed to a
			// program, not sentence structure. Skipping these commands let
			// a section whose other command passed verdict `passed` over a
			// check that never ran — unearned green, the worse direction
			// for this heuristic to be wrong in.
			name: "quoted punctuation does not make a command prose",
			content: "## Verification\n- Artifact: test -f required-artifact && echo 'Build passed.'\n" +
				"- Greet: echo 'Done. Next step.'\n- Inner: sh -c \"echo done. bye\"\n" +
				"- Sub: test -n \"$(ls -A dist)\"\n",
			wantFound: true,
			wantSteps: []planStep{
				{Label: "Artifact", Command: "test -f required-artifact && echo 'Build passed.'"},
				{Label: "Greet", Command: "echo 'Done. Next step.'"},
				{Label: "Inner", Command: `sh -c "echo done. bye"`},
				{Label: "Sub", Command: `test -n "$(ls -A dist)"`},
			},
		},
		{
			// The prose heuristic must not eat real commands: a dot in a
			// path, a `./...` package pattern, a `--` separator.
			name: "commands that contain dots are still commands",
			content: "## Verification\n- Test: go test ./...\n- Lint: bash scripts/lint.sh\n" +
				"- Unit: npm run test -w client -- --maxWorkers=2\n- Find: find . -name '*.java'\n",
			wantFound: true,
			wantSteps: []planStep{
				{Label: "Test", Command: "go test ./..."},
				{Label: "Lint", Command: "bash scripts/lint.sh"},
				{Label: "Unit", Command: "npm run test -w client -- --maxWorkers=2"},
				{Label: "Find", Command: "find . -name '*.java'"},
			},
		},
		{
			name:      "a prose value too long to be a command is skipped",
			content:   "## Verification\n- Smoke: " + strings.Repeat("run the app and click around a lot ", 12) + "\n",
			wantFound: true,
			wantSteps: []planStep{{Label: "Smoke", Skip: "prose, not a command (too long to be one)"}},
		},
		{
			// The cap stays, but it must SAY it dropped lines: a prefix the
			// harness ran is not verification of the whole section.
			name:          "the section is capped, and the cap is reported",
			content:       "## Verification\n" + strings.Repeat("- Build: make\n", verifyMaxSteps+5),
			wantFound:     true,
			wantTruncated: true,
			wantSteps: func() []planStep {
				steps := make([]planStep, verifyMaxSteps)
				for i := range steps {
					steps[i] = planStep{Label: "Build", Command: "make"}
				}
				return steps
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed := parsePlanVerification(tc.content)
			if parsed.Found != tc.wantFound {
				t.Fatalf("found = %v, want %v", parsed.Found, tc.wantFound)
			}
			if parsed.Truncated != tc.wantTruncated {
				t.Errorf("truncated = %v, want %v", parsed.Truncated, tc.wantTruncated)
			}
			if parsed.Fence != tc.wantFence {
				t.Errorf("fence = %q, want %q", parsed.Fence, tc.wantFence)
			}
			if len(parsed.Steps) != len(tc.wantSteps) {
				t.Fatalf("got %d steps %+v, want %d", len(parsed.Steps), parsed.Steps, len(tc.wantSteps))
			}
			for i, want := range tc.wantSteps {
				if parsed.Steps[i] != want {
					t.Errorf("step %d = %+v, want %+v", i, parsed.Steps[i], want)
				}
			}
		})
	}
}

func TestRunPlanVerificationRecordsExitCodes(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: exit 0\n- Test: exit 7\n- Blackbox: click around\n")

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status != verificationFailed {
		t.Fatalf("status = %q, want %q (one command exited 7)", v.Status, verificationFailed)
	}
	if !strings.Contains(v.Reason, "Test") {
		t.Errorf("reason = %q, want it to name the command that failed", v.Reason)
	}
	if len(v.Commands) != 3 {
		t.Fatalf("got %d recorded commands, want 3", len(v.Commands))
	}
	if got := v.Commands[0]; got.Status != verifyStepPassed || got.ExitCode == nil || *got.ExitCode != 0 {
		t.Errorf("Build = %+v, want passed with an explicit exit 0", got)
	}
	if got := v.Commands[1]; got.Status != verifyStepFailed || got.ExitCode == nil || *got.ExitCode != 7 {
		t.Errorf("Test = %+v, want failed with exit 7", got)
	}
	if got := v.Commands[2]; got.Status != verifyStepSkipped || got.Reason == "" {
		t.Errorf("Blackbox = %+v, want skipped with a reason", got)
	}
}

// The failure #300 reported: the agent's own commands were green, and the
// one it never re-ran was not. The harness runs what the plan names.
func TestRunPlanVerificationCatchesTheCompileItNeverRan(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: echo 'error TS2339: Property _isPending does not exist' >&2; exit 2\n")

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status != verificationFailed {
		t.Fatalf("status = %q, want %q", v.Status, verificationFailed)
	}
	if !strings.Contains(v.Commands[0].Output, "TS2339") {
		t.Errorf("output excerpt = %q, want the compiler error it printed", v.Commands[0].Output)
	}
}

func TestRunPlanVerificationPasses(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: true\n- Test: true\n")

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status != verificationPassed {
		t.Fatalf("status = %q, want %q", v.Status, verificationPassed)
	}
	if v.Reason != "" {
		t.Errorf("reason = %q, want empty for a clean pass", v.Reason)
	}
	for _, c := range v.Commands {
		if c.Output != "" {
			t.Errorf("%s carried output %q — only a command that did not pass should", c.Label, c.Output)
		}
	}
}

// Every "nothing ran" path must say so, and must not look like a pass.
func TestRunPlanVerificationNotRun(t *testing.T) {
	requireShell(t)
	cases := []struct {
		name       string
		setup      func(t *testing.T) (string, *gogit.Repository)
		wantReason string
	}{
		{
			name: "no plan at all",
			setup: func(t *testing.T) (string, *gogit.Repository) {
				return writePlan(t, "# Plan\n")
			},
			wantReason: "no ## Verification section",
		},
		{
			name: "no docs/plan.md in the workspace",
			setup: func(t *testing.T) (string, *gogit.Repository) {
				dir, repo := writePlan(t, "# Plan\n")
				if err := os.Remove(filepath.Join(dir, planPath)); err != nil {
					t.Fatalf("remove plan: %v", err)
				}
				return dir, repo
			},
			wantReason: "not found",
		},
		{
			name: "a Verification section with nothing in it",
			setup: func(t *testing.T) (string, *gogit.Repository) {
				return writePlan(t, "## Verification\n\n## Notes\n")
			},
			wantReason: "is empty",
		},
		{
			// Must stay notRun after #336. The plan skill specifies
			// Blackbox as manual steps with no exit code, so a section
			// that is only Blackbox genuinely has nothing to score — it
			// was read and understood, unlike the fenced case, and
			// failing the stage on it would fail a plan that did as it
			// was asked.
			name: "a Verification section naming only manual steps",
			setup: func(t *testing.T) (string, *gogit.Repository) {
				return writePlan(t, "## Verification\n- Blackbox: start the app and click around\n- Test: none\n")
			},
			wantReason: "names no command to run",
		},
		{
			// Must stay notRun: a manual-only section does not become an
			// unreadable one by illustrating a step with a code block.
			name: "a Blackbox section whose manual steps include a fenced snippet",
			setup: func(t *testing.T) (string, *gogit.Repository) {
				return writePlan(t, "## Verification\n- Blackbox: start the app and check the page\n"+
					"  ```bash\n  npm start\n  ```\n- Test: none\n")
			},
			wantReason: "names no command to run",
		},
		{
			name: "a Verification section whose only line is a Blackbox paragraph",
			setup: func(t *testing.T) (string, *gogit.Repository) {
				return writePlan(t, "## Verification\n- Blackbox: start the app with npm run start:dev "+
					"and check the applications table loads\n")
			},
			wantReason: "names no command to run",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, repo := tc.setup(t)
			v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())
			if v == nil {
				t.Fatal("verification is nil — an unmeasured run must still be recorded")
			}
			if v.Status != verificationNotRun {
				t.Fatalf("status = %q, want %q — silence must not read as green", v.Status, verificationNotRun)
			}
			if v.failed() {
				t.Error("notRun must not report as failed — it is an absent measurement, not a bad one")
			}
			if !strings.Contains(v.Reason, tc.wantReason) {
				t.Errorf("reason = %q, want it to mention %q", v.Reason, tc.wantReason)
			}
		})
	}
}

// TestRunPlanVerificationIncompleteWhenThePlansCommandsAreUnreadable is
// #336's measurement as a test. A `## Verification` section whose commands
// sit inside a fenced block was read by the harness and not understood by
// it; that is a gap, not an absent measurement, and the difference matters
// because `notRun` never fails a stage even under HARNESS_VERIFY_ENFORCE=on
// while `incomplete` does. Both shapes below are the same plan — the second
// differs by one shortened sentence, the edit that used to flip the verdict
// between a bogus `failed` and a stage-passing `notRun`.
func TestRunPlanVerificationIncompleteWhenThePlansCommandsAreUnreadable(t *testing.T) {
	requireShell(t)
	cases := []struct {
		name    string
		content string
	}{
		{name: "the plan agent's own Verification section", content: planFromRealRun},
		{name: "the same section with its prose cut to the bare word", content: planFromRealRunBareSkip},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, repo := writePlan(t, tc.content)
			v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())
			if v.Status != verificationIncomplete {
				t.Fatalf("status = %q (reason %q), want %q — a section the harness could not read is not "+
					"a section with nothing in it", v.Status, v.Reason, verificationIncomplete)
			}
			if !v.unmet() {
				t.Error("an unreadable Verification section must count as unmet under enforcement")
			}
			// The reason has to tell a reader WHY nothing ran, or the next
			// person to see it writes the same plan again.
			for _, want := range []string{"fenced", "```bash"} {
				if !strings.Contains(v.Reason, want) {
					t.Errorf("reason = %q, want it to mention %q", v.Reason, want)
				}
			}
			// Nothing was handed to a shell: the prose line is not a
			// command, and the fence's contents were never read.
			for _, c := range v.Commands {
				if c.Command != "" {
					t.Errorf("recorded command %q — the plan named none the harness can run", c.Command)
				}
			}
		})
	}
}

// TestRunPlanVerificationRunsAChecksQuotedPunctuation is the false pass the
// prose heuristic first allowed. `test -f required-artifact && echo 'Build
// passed.'` is a real check; read as prose it was skipped, and the section's
// other command passing then verdicted the whole pass `passed` over a
// missing artefact. A skipped command is the worse way for the heuristic to
// be wrong, because the gap renders as green.
func TestRunPlanVerificationRunsAChecksQuotedPunctuation(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: true\n"+
		"- Artifact: test -f required-artifact && echo 'Build passed.'\n")

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status != verificationFailed {
		t.Fatalf("status = %q (reason %q), want %q — the artefact is missing and the check must run",
			v.Status, v.Reason, verificationFailed)
	}
	if len(v.Commands) != 2 {
		t.Fatalf("got %d commands %+v, want 2", len(v.Commands), v.Commands)
	}
	if v.Commands[1].Status != verifyStepFailed {
		t.Errorf("the artefact check recorded %+v, want it run and failed", v.Commands[1])
	}
}

// TestRunPlanVerificationReadsTheCommandOutOfItsMarkdown runs the two lines
// real plans wrote on a local-model run: the bold-colon label and a code span
// with a remark after it. Both went to `sh -c` as written and recorded a
// failure (`README.md: command not found`, `syntax error near unexpected
// token `if'`) for commands that pass.
func TestRunPlanVerificationReadsTheCommandOutOfItsMarkdown(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- **Build:** `true`\n"+
		"- Test: `true` (if tests exist).\n")

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status != verificationPassed {
		t.Fatalf("status = %q (reason %q), want %q", v.Status, v.Reason, verificationPassed)
	}
	for i, c := range v.Commands {
		if c.Command != "true" {
			t.Errorf("command %d ran %q, want %q", i, c.Command, "true")
		}
	}
}

func TestVerifyUnwrapMarkdown(t *testing.T) {
	cases := []struct{ name, value, want string }{
		{"plain command", "mvn clean package", "mvn clean package"},
		{"whole value a code span", "`mvn -q clean compile`", "mvn -q clean compile"},
		{"bold colon left on the value", "** `mvn clean package`", "mvn clean package"},
		{"bold colon, no code span", "** mvn clean package", "mvn clean package"},
		{"italic colon", "* `npm test`", "npm test"},
		{"bold colon and nothing else", "**", ""},
		{"bold colon then none", "** none", "none"},
		{"code span inside bold", "**`make test`**", "make test"},
		{"code span then a remark", "`mvn test` (if tests exist).", "mvn test"},
		{"code span then a dash remark", "`go test ./...` — runs the unit tests", "go test ./..."},
		{"double-backtick span keeps inner backticks", "`` echo `date` `` (prints the date)", "echo `date`"},
		{
			// Two commands: picking one would skip the other, so the value
			// stays whole and fails loudly instead of passing quietly.
			"two code spans stay whole",
			"`mvn package` then `java -jar target/app.jar`",
			"`mvn package` then `java -jar target/app.jar`",
		},
		{
			// The text after the span is more command: dropping it would
			// skip the smoke check and pass without it.
			"code span then && stays whole",
			"`mvn package` && ./smoke.sh",
			"`mvn package` && ./smoke.sh",
		},
		{"code span then || stays whole", "`mvn test` || cat target/surefire-reports/*.txt", "`mvn test` || cat target/surefire-reports/*.txt"},
		{"code span then ; stays whole", "`mvn package`; ./smoke.sh", "`mvn package`; ./smoke.sh"},
		{"code span then a pipe stays whole", "`mvn test` | tee test.log", "`mvn test` | tee test.log"},
		{"code span then a redirect stays whole", "`mvn test` > test.log", "`mvn test` > test.log"},
		{"unclosed code span stays whole", "`mvn package", "`mvn package"},
		{"empty code span stays whole", "`` (nothing)", "`` (nothing)"},
		// Not Markdown: a command that starts with a glob character or uses
		// backticks after its first word keeps them.
		{"glob argument", "ls *.jar", "ls *.jar"},
		{"leading glob path", "*/gradlew build", "*/gradlew build"},
		{"backticks mid-command", "test -n `git status --porcelain`", "test -n `git status --porcelain`"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := verifyUnwrapMarkdown(tc.value); got != tc.want {
				t.Errorf("verifyUnwrapMarkdown(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}

func TestClassifyVerifyItemTrailingRemark(t *testing.T) {
	requireShell(t)
	cases := []struct {
		name, value string
		want        planStep
	}{
		{
			// #359, from a real run.
			name:  "a remark after the command",
			value: "mvn clean package -DskipTests (then without -DskipTests to verify tests if desired)",
			want: planStep{
				Command: "mvn clean package -DskipTests",
				Remark:  "(then without -DskipTests to verify tests if desired)",
			},
		},
		{
			name:  "a nested remark with an apostrophe and a full stop",
			value: "npm test (don't add flags (yet)).",
			want:  planStep{Command: "npm test", Remark: "(don't add flags (yet))"},
		},
		{
			name:  "a code span and a remark holding shell characters",
			value: "`mvn package` (unit tests; no integration tests)",
			want:  planStep{Command: "mvn package", Remark: "(unit tests; no integration tests)"},
		},
		{
			name:  "a subshell is part of the command",
			value: "cd app && (mvn test)",
			want:  planStep{Command: "cd app && (mvn test)"},
		},
		{
			name:  "quoted parentheses are an argument",
			value: "grep -q 'main (string)' 'a (1)'",
			want:  planStep{Command: "grep -q 'main (string)' 'a (1)'"},
		},
		{
			name:  "parentheses in the middle",
			value: "mvn package (fast) -DskipTests",
			want:  planStep{Command: "mvn package (fast) -DskipTests", Unreadable: true},
		},
		{
			name:  "no space before the parentheses",
			value: "ls file(1)",
			want:  planStep{Command: "ls file(1)", Unreadable: true},
		},
		{
			name:  "unbalanced",
			value: "mvn test (if any",
			want:  planStep{Command: "mvn test (if any", Unreadable: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.want.Label = "Build"
			if got := classifyVerifyItem("Build", tc.value); got != tc.want {
				t.Errorf("classifyVerifyItem(%q)\n got %+v\nwant %+v", tc.value, got, tc.want)
			}
		})
	}
}

func TestRunPlanVerificationTrailingRemark(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: true (then again with tests)\n")
	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())
	if v.Status != verificationPassed {
		t.Fatalf("status = %q (reason %q), want %q", v.Status, v.Reason, verificationPassed)
	}
	if c := v.Commands[0]; c.Command != "true" || !strings.Contains(c.Reason, "(then again with tests)") {
		t.Errorf("Build = %+v, want `true` recorded with the remark it dropped", c)
	}

	dir, repo = writePlan(t, "## Verification\n- Build: true\n- Test: true (fast) again\n")
	v = runPlan(context.Background(), dir, repo, time.Minute, newRedactor())
	if v.Status != verificationIncomplete || !strings.Contains(v.Reason, "Test was not measured") {
		t.Errorf("status = %q (reason %q), want %q naming the line sh cannot parse",
			v.Status, v.Reason, verificationIncomplete)
	}
}

// TestClassifyVerifyItemNeverRunsProse pins the shapes that must not reach
// `sh -c`, and the ones that must still get there.
func TestClassifyVerifyItemNeverRunsProse(t *testing.T) {
	cases := []struct {
		name        string
		label       string
		value       string
		wantCommand string
	}{
		{
			// The measured case: `/bin/sh: skipped: command not found`
			// recorded as this tree's verification result (#336).
			name:  "a skip word followed by a sentence of reasoning",
			label: "Runtime verification",
			value: realRunProse,
		},
		{
			name:  "a sentence with no skip word",
			label: "Runtime",
			value: "not needed — the type system enforces correctness.",
		},
		{
			name:  "two sentences",
			label: "Smoke",
			value: "Start the app. Then click through the applications table.",
		},
		{name: "an explicit none", label: "Test", value: "none"},
		{
			// Both from a local-model plan: a sentence that ends on the
			// command it names ran whole and failed on `If: command not
			// found`.
			name:        "a sentence ending on a code span runs the span",
			label:       "Test",
			value:       "If tests exist, run `mvn test`.",
			wantCommand: "mvn test",
		},
		{
			// Optional or not, a named check runs: skipping it would leave
			// a pass over a check that never ran.
			name:        "a sentence naming its command mid-way runs the span",
			label:       "Deployment",
			value:       "Build native image if desired via `mvn package -Pnative`.",
			wantCommand: "mvn package -Pnative",
		},
		{
			name:        "a sentence with a span before its end runs the span",
			label:       "Test",
			value:       "Run `mvn test` to check the services.",
			wantCommand: "mvn test",
		},
		{
			// Two commands in a sentence: run whole so it fails loudly.
			name:        "a sentence naming two commands runs whole",
			label:       "Run",
			value:       "Build with `mvn package`, then start `java -jar target/app.jar`.",
			wantCommand: "Build with `mvn package`, then start `java -jar target/app.jar`.",
		},
		{
			name:  "a sentence with an empty span is still prose",
			label: "Test",
			value: "Nothing to run here: ` `.",
		},
		{
			name:        "a lone code span with a full stop is its command",
			label:       "Test",
			value:       "`mvn test`.",
			wantCommand: "mvn test",
		},
		{
			// Two commands: run whole so it fails loudly, never skipped.
			name:        "two code spans ending in a full stop still run",
			label:       "Run",
			value:       "`mvn package` then `java -jar target/app.jar`.",
			wantCommand: "`mvn package` then `java -jar target/app.jar`.",
		},
		{
			name:        "a command whose argument is a dotted path",
			label:       "Build",
			value:       "mvn -q -f pom.xml clean verify",
			wantCommand: "mvn -q -f pom.xml clean verify",
		},
		{
			name:        "a command sourcing a file",
			label:       "Test",
			value:       ". ./scripts/env.sh && npm test",
			wantCommand: ". ./scripts/env.sh && npm test",
		},
		{
			name:        "the real plan's own commands, had they been list items",
			label:       "Typecheck",
			value:       "npm run tsc -w client",
			wantCommand: "npm run tsc -w client",
		},
		{
			// A skipped command is worse than a wrongly-run prose line: it
			// leaves a `passed` verdict over a check that never ran.
			name:        "a check whose quoted argument ends a sentence",
			label:       "Artifact",
			value:       "test -f required-artifact && echo 'Build passed.'",
			wantCommand: "test -f required-artifact && echo 'Build passed.'",
		},
		{
			name:        "a command substitution",
			label:       "Dist",
			value:       `test -n "$(ls -A dist)"`,
			wantCommand: `test -n "$(ls -A dist)"`,
		},
		{
			name:        "an either-or shell operator",
			label:       "Build",
			value:       "mvn -q verify || mvn -q -X verify",
			wantCommand: "mvn -q verify || mvn -q -X verify",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			step := classifyVerifyItem(tc.label, tc.value)
			if step.Command != tc.wantCommand {
				t.Errorf("command = %q, want %q", step.Command, tc.wantCommand)
			}
			if tc.wantCommand == "" && step.Skip == "" {
				t.Error("a line that is not a command must be skipped WITH a reason, not dropped silently")
			}
		})
	}
}

func TestRunPlanVerificationTimesOut(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: sleep 30\n")

	start := time.Now()
	v := runPlan(context.Background(), dir, repo, 300*time.Millisecond, newRedactor())
	elapsed := time.Since(start)

	if elapsed > 15*time.Second {
		t.Fatalf("took %s — the per-command timeout did not bound the command", elapsed)
	}
	if v.Status != verificationFailed {
		t.Fatalf("status = %q, want %q — a command that never exits is not a pass", v.Status, verificationFailed)
	}
	if got := v.Commands[0]; got.Status != verifyStepTimedOut {
		t.Errorf("Build = %+v, want %q", got, verifyStepTimedOut)
	}
	if v.Commands[0].ExitCode != nil {
		t.Errorf("exitCode = %d, want none recorded for a command that never exited", *v.Commands[0].ExitCode)
	}
}

// A timeout must take the work down with the shell, not just the shell.
func TestRunPlanVerificationTimeoutKillsTheChild(t *testing.T) {
	requireShell(t)
	if runtime.GOOS == "windows" {
		t.Skip("process groups are a unix concept")
	}
	marker := filepath.Join(t.TempDir(), "still-running")
	// The shell backgrounds a child that would touch the marker well after
	// the deadline; killing only `sh` would leave it to do so.
	dir, repo := writePlan(t, "## Verification\n- Build: sh -c 'sleep 2; touch "+marker+"' & wait\n")

	runPlan(context.Background(), dir, repo, 200*time.Millisecond, newRedactor())

	time.Sleep(3 * time.Second)
	if _, err := os.Stat(marker); err == nil {
		t.Error("the backgrounded child survived the timeout — the process group was not killed")
	}
}

func TestRunPlanVerificationAbortedRunIsNotAFailure(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: true\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	v := runPlan(ctx, dir, repo, time.Minute, newRedactor())

	if v.failed() {
		t.Errorf("status = %q — a cancelled run did not measure a failure, it measured nothing", v.Status)
	}
	if !v.incomplete() {
		t.Errorf("status = %q, want %q — nothing was measured, so this is not a pass", v.Status, verificationIncomplete)
	}
	if got := v.Commands[0]; got.Status != verifyStepAborted {
		t.Errorf("Build = %+v, want %q", got, verifyStepAborted)
	}
}

func TestRunPlanVerificationRedactsSecrets(t *testing.T) {
	requireShell(t)
	const token = "ghp_sup3rs3cret"
	dir, repo := writePlan(t, "## Verification\n- Build: echo "+token+"; exit 1\n")

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor(token))

	blob, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(blob), token) {
		t.Errorf("the recorded verification leaked a secret: %s", blob)
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	b := &tailBuffer{limit: 10}
	for _, chunk := range []string{"aaaaa", "bbbbb", "ccccc"} {
		if n, err := b.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	if got := b.String(); got != "…bbbbbccccc" {
		t.Errorf("String() = %q, want the last 10 bytes marked as a tail", got)
	}

	// One write larger than the whole limit is also bounded.
	big := &tailBuffer{limit: 4}
	if _, err := big.Write([]byte(strings.Repeat("z", 1000))); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := big.String(); got != "…zzzz" {
		t.Errorf("String() = %q, want 4 bytes", got)
	}
}

// The blob must shed output before verdicts, and the verdict last of all:
// a reader who finds no verification cannot tell a checked run from an
// unchecked one.
func TestTerminationLogTrimsVerificationOutputBeforeTheVerdict(t *testing.T) {
	code := 1
	term := terminationBlob{
		ExitCode: 0,
		Outcome:  outcomeSucceeded.String(),
		Verification: &verification{
			Status: verificationFailed,
			Reason: "Build failed: npm run build",
		},
	}
	for i := 0; i < verifyMaxSteps; i++ {
		term.Verification.Commands = append(term.Verification.Commands, verificationStep{
			Label:    "Build",
			Command:  strings.Repeat("c", verifyCommandLen),
			Status:   verifyStepFailed,
			ExitCode: &code,
			Output:   strings.Repeat("o", verifyOutputBlob),
		})
	}
	term.StopReason = strings.Repeat("s", 2000)

	path := filepath.Join(t.TempDir(), "termination-log")
	writeTerminationLog(path, term)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read termination log: %v", err)
	}
	if len(data) > maxTerminationLogBytes {
		t.Fatalf("wrote %d bytes, over the kubelet's %d-byte ceiling", len(data), maxTerminationLogBytes)
	}
	var got terminationBlob
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("termination log is not valid JSON: %v\n%s", err, data)
	}
	if got.Verification == nil || got.Verification.Status != verificationFailed {
		t.Fatalf("verification verdict did not survive trimming: %s", data)
	}
	for _, c := range got.Verification.Commands {
		if c.Output != "" {
			t.Errorf("output excerpts should be shed first, got %q", c.Output)
		}
	}

	// The caller's own copy must be untouched — the run already logged it.
	if term.Verification.Commands[0].Output == "" {
		t.Error("writeTerminationLog mutated the caller's verification record")
	}
}

// requireShell skips on a platform with no /bin/sh to run commands with.
func requireShell(t *testing.T) {
	t.Helper()
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skipf("no /bin/sh: %v", err)
	}
}

// A pass must name the commit it describes, and that commit must be the
// one the final push sends.
func TestRunPlanVerificationRecordsTheCommitBeingPushed(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: true\n")
	tip, err := repo.Reference(plumbing.NewBranchReferenceName(verifyBranch), true)
	if err != nil {
		t.Fatalf("resolve %s: %v", verifyBranch, err)
	}

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status != verificationPassed {
		t.Fatalf("status = %q, want %q", v.Status, verificationPassed)
	}
	if v.Commit != tip.Hash().String() {
		t.Errorf("commit = %q, want the tip of %s (%s)", v.Commit, verifyBranch, tip.Hash())
	}
}

// git.Push sends refs/heads/<branch> even when HEAD is elsewhere (#281). An
// agent can commit a broken migration onto the branch and then check out a
// passing commit; the harness must not report a pass for a tree that is not
// the one being pushed.
func TestRunPlanVerificationRefusesWhenHEADIsNotTheBranchBeingPushed(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: true\n")
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	// The branch moves on to a commit whose plan would fail…
	broken := commitPlan(t, dir, repo, "## Verification\n- Build: exit 1\n")
	// …and the agent checks the passing commit back out, leaving HEAD
	// detached at it while the branch still points at the broken one.
	base, err := repo.CommitObject(broken)
	if err != nil {
		t.Fatalf("commit object: %v", err)
	}
	parent, err := base.Parent(0)
	if err != nil {
		t.Fatalf("parent: %v", err)
	}
	if err := wt.Checkout(&gogit.CheckoutOptions{Hash: parent.Hash, Force: true}); err != nil {
		t.Fatalf("detach at %s: %v", parent.Hash, err)
	}

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status == verificationPassed {
		t.Fatalf("status = %q — the checked tree is not the commit being pushed, so this is not a pass", v.Status)
	}
	if !v.incomplete() {
		t.Errorf("status = %q, want %q", v.Status, verificationIncomplete)
	}
	if !strings.Contains(v.Reason, verifyBranch) {
		t.Errorf("reason = %q, want it to name the branch and both commits", v.Reason)
	}
	if v.Commit != "" {
		t.Errorf("commit = %q, want empty — nothing was verified", v.Commit)
	}
}

// A tracked file edited but not committed means the tree the commands saw is
// not the tree the push sends.
func TestRunPlanVerificationIncompleteWhenTrackedFilesDifferFromTheCommit(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: true\n")
	if err := os.WriteFile(filepath.Join(dir, planPath), []byte("## Verification\n- Build: true\n# edited\n"), 0o644); err != nil {
		t.Fatalf("dirty the plan: %v", err)
	}

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if !v.incomplete() {
		t.Fatalf("status = %q, want %q — the working tree is not the committed tree", v.Status, verificationIncomplete)
	}
	if !strings.Contains(v.Reason, planPath) {
		t.Errorf("reason = %q, want it to name the differing path", v.Reason)
	}
}

// The reviewer's case: a source file the agent created and never committed
// makes the build pass in the working directory, while a clean checkout of
// the pushed commit does not have the file and fails. The pass must not
// stand — the commands did not run on the tree being pushed.
func TestRunPlanVerificationIncompleteWhenAnUntrackedSourceFileMakesItPass(t *testing.T) {
	requireShell(t)
	// Build succeeds only while Helper.java is present, and Helper.java is
	// never committed, so the commit being pushed does not compile.
	dir, repo := writePlan(t, "## Verification\n- Build: test -f Helper.java\n")
	if err := os.WriteFile(filepath.Join(dir, "Helper.java"), []byte("class Helper {}\n"), 0o644); err != nil {
		t.Fatalf("write untracked source: %v", err)
	}

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status == verificationPassed {
		t.Fatalf("status = passed — the build only passed because of a file the commit does not contain")
	}
	if !v.incomplete() {
		t.Fatalf("status = %q, want %q", v.Status, verificationIncomplete)
	}
	if !strings.Contains(v.Reason, "Helper.java") {
		t.Errorf("reason = %q, want it to name the uncommitted file", v.Reason)
	}
	// The command still ran: a failure on a superset of the commit is a
	// real failure, so the evidence is kept either way.
	if len(v.Commands) != 1 || v.Commands[0].Status != verifyStepPassed {
		t.Errorf("commands = %+v, want the Build recorded as it actually exited", v.Commands)
	}
}

// A measured failure still wins over the uncommitted-tree gap: it is the
// actionable finding, and the extra files cannot have caused it.
func TestRunPlanVerificationFailureOutranksAnUncommittedTree(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: exit 4\n")
	if err := os.WriteFile(filepath.Join(dir, "Stray.java"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write untracked source: %v", err)
	}

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status != verificationFailed {
		t.Fatalf("status = %q, want %q", v.Status, verificationFailed)
	}
}

// Build output the project ignores is not uncommitted input: git excludes
// it, so it must not cost the run its pass.
func TestRunPlanVerificationIgnoresGitignoredBuildOutput(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: true\n")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("node_modules/\ntarget/\n"), 0o644); err != nil {
		t.Fatalf("write gitignore: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if _, err := wt.Add(".gitignore"); err != nil {
		t.Fatalf("git add .gitignore: %v", err)
	}
	if _, err := wt.Commit("ignore build output", &gogit.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
	}); err != nil {
		t.Fatalf("git commit: %v", err)
	}
	for _, rel := range []string{"node_modules/pkg/index.js", "target/classes/App.class"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(filepath.Join(dir, rel), []byte("x"), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status != verificationPassed {
		t.Errorf("status = %q (%s), want %q — ignored build output is not uncommitted input",
			v.Status, v.Reason, verificationPassed)
	}
}

// The one untracked file the harness writes itself is exempt: it is not the
// agent's uncommitted work and says nothing about the commit.
func TestRunPlanVerificationIgnoresTheHarnessOwnAnalysisFile(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: true\n")
	if err := os.MkdirAll(filepath.Join(dir, ".konveyor"), 0o755); err != nil {
		t.Fatalf("mkdir .konveyor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".konveyor", "analysis.json"), []byte("[]"), 0o644); err != nil {
		t.Fatalf("write analysis: %v", err)
	}

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status != verificationPassed {
		t.Errorf("status = %q (%s), want %q — the harness wrote that file itself",
			v.Status, v.Reason, verificationPassed)
	}
	// Any OTHER untracked file in the same directory still counts.
	if err := os.WriteFile(filepath.Join(dir, ".konveyor", "scratch.json"), []byte("{}"), 0o644); err != nil {
		t.Fatalf("write scratch: %v", err)
	}
	if v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor()); !v.incomplete() {
		t.Errorf("status = %q, want %q — only the harness's own file is exempt", v.Status, verificationIncomplete)
	}
}

// Cancellation AFTER a command has passed: the build passes, the run is
// cancelled while the test command is running, and the test is never
// measured. The verdict must not be the build's.
func TestRunPlanVerificationCancelledMidPassIsIncomplete(t *testing.T) {
	requireShell(t)
	marker := filepath.Join(t.TempDir(), "build-ran")
	// Build touches the marker and exits; Test then sleeps long enough to
	// be interrupted. The watcher below cancels once the marker appears and
	// a beat has passed, so Build has certainly exited and Test has
	// certainly started.
	dir, repo := writePlan(t, "## Verification\n- Build: touch "+marker+"\n- Test: sleep 5\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(marker); err == nil {
				time.Sleep(200 * time.Millisecond)
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	v := runPlan(ctx, dir, repo, time.Minute, newRedactor())

	if v.Status == verificationPassed {
		t.Fatalf("status = passed — Test was never measured, so the pass is unearned")
	}
	if !v.incomplete() {
		t.Fatalf("status = %q, want %q", v.Status, verificationIncomplete)
	}
	if !strings.Contains(v.Reason, "Test") {
		t.Errorf("reason = %q, want it to name the command that went unmeasured", v.Reason)
	}
	if len(v.Commands) != 2 {
		t.Fatalf("recorded %d commands, want 2", len(v.Commands))
	}
	if got := v.Commands[0]; got.Status != verifyStepPassed {
		t.Errorf("Build = %+v, want it recorded as passed — it did pass", got)
	}
	if got := v.Commands[1]; got.Status != verifyStepAborted {
		t.Errorf("Test = %+v, want %q — the gap must be visible per command, not only in the verdict",
			got, verifyStepAborted)
	}
}

// settle is the aggregation on its own: one passing command plus one the
// harness never measured is not a pass, whatever order they come in.
func TestSettlePassedPlusUnmeasuredIsIncomplete(t *testing.T) {
	zero := 0
	v := &verification{Status: verificationPassed, Commit: "abc123abc123", Commands: []verificationStep{
		{Label: "Build", Status: verifyStepPassed, ExitCode: &zero},
		{Label: "Test", Status: verifyStepAborted, Reason: "run cancelled during this command"},
	}}

	v.settle(newRedactor())

	if v.Status != verificationIncomplete {
		t.Fatalf("status = %q, want %q", v.Status, verificationIncomplete)
	}
	if !strings.Contains(v.Reason, "Test") {
		t.Errorf("reason = %q, want it to name Test", v.Reason)
	}
}

// The step cap hid a failing command behind a prefix of passing ones: six
// passing commands then `Test: exit 7` reported passed, and the failure
// never ran or appeared in the record.
func TestRunPlanVerificationStepCapIsIncompleteNotPassed(t *testing.T) {
	requireShell(t)
	plan := "## Verification\n" + strings.Repeat("- Build: true\n", verifyMaxSteps) + "- Test: exit 7\n"
	dir, repo := writePlan(t, plan)

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status == verificationPassed {
		t.Fatalf("status = passed — a command past the cap never ran, so the section was not verified")
	}
	if !v.incomplete() {
		t.Fatalf("status = %q, want %q", v.Status, verificationIncomplete)
	}
	if !strings.Contains(v.Reason, "not run") {
		t.Errorf("reason = %q, want it to say the remaining commands were not run", v.Reason)
	}
	if len(v.Commands) != verifyMaxSteps {
		t.Errorf("recorded %d commands, want the cap of %d", len(v.Commands), verifyMaxSteps)
	}
}

// A real failure outranks a gap: it is the actionable finding.
func TestRunPlanVerificationFailureOutranksAnIncompleteGap(t *testing.T) {
	requireShell(t)
	plan := "## Verification\n- Build: exit 3\n" + strings.Repeat("- Lint: true\n", verifyMaxSteps) + "- Test: true\n"
	dir, repo := writePlan(t, plan)

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status != verificationFailed {
		t.Fatalf("status = %q, want %q — a measured failure is the most actionable result", v.Status, verificationFailed)
	}
	if !strings.Contains(v.Reason, "Build") {
		t.Errorf("reason = %q, want it to name the failing command", v.Reason)
	}
}

// unmet is what enforcement acts on: failed and incomplete yes, notRun no.
func TestVerificationUnmet(t *testing.T) {
	cases := []struct {
		status string
		want   bool
	}{
		{verificationFailed, true},
		{verificationIncomplete, true},
		{verificationPassed, false},
		{verificationNotRun, false},
	}
	for _, tc := range cases {
		v := &verification{Status: tc.status}
		if got := v.unmet(); got != tc.want {
			t.Errorf("(%s).unmet() = %v, want %v", tc.status, got, tc.want)
		}
	}
	var none *verification
	if none.unmet() {
		t.Error("a nil verification must not read as unmet")
	}
}

// The plan skill asks for Blackbox as "steps to start the app and verify key
// business flows still work", and a model that writes those steps as
// sub-bullets gives each one a label. Read on its own, `Start the app` is a
// command — and `mvn quarkus:dev` never exits, so the harness would spend a
// whole timeout on it and record a measured failure over a plan whose every
// scorable command passed.
func TestParsePlanVerificationNestedProseStepsAreNotCommands(t *testing.T) {
	content := "## Verification\n" +
		"- Build: mvn -q clean compile\n" +
		"- Blackbox:\n" +
		"  - Start the app: mvn quarkus:dev\n" +
		"  - Check the endpoint: curl -sf localhost:8080/q/health\n" +
		"- Test: mvn test\n"

	parsed := parsePlanVerification(content)
	steps := parsed.Steps

	if !parsed.Found {
		t.Fatal("found = false, want the section")
	}
	if len(steps) != 5 {
		t.Fatalf("got %d steps %+v, want 5", len(steps), steps)
	}
	for _, i := range []int{2, 3} {
		if steps[i].runnable() {
			t.Errorf("step %d = %+v, want it skipped as part of the Blackbox steps", i, steps[i])
		}
		if !strings.Contains(steps[i].Skip, "Blackbox") {
			t.Errorf("step %d skip = %q, want it to name the prose line it belongs to", i, steps[i].Skip)
		}
	}
	// A sibling back at the parent's indentation closes the block: the
	// nesting is what makes a line prose, not where it sits in the list.
	if steps[4].Command != "mvn test" {
		t.Errorf("step 4 = %+v, want the un-nested Test line still read as a command", steps[4])
	}
}

// A subsection heading ends an open manual list. Without that, proseIndent
// survives the heading and the first indented item under the new subsection
// reads as another of Blackbox's manual steps — so a plan whose only real
// command sits under a "### Automated checks" heading passes having run
// nothing but the lines above it.
func TestParsePlanVerificationHeadingEndsTheManualList(t *testing.T) {
	content := "## Verification\n" +
		"- Build: true\n" +
		"- Blackbox: manually check the application\n" +
		"\n" +
		"### Automated checks\n" +
		"  - Test: exit 7\n"

	parsed := parsePlanVerification(content)
	steps := parsed.Steps

	if !parsed.Found {
		t.Fatal("found = false, want the section")
	}
	if len(steps) != 3 {
		t.Fatalf("got %d steps %+v, want 3", len(steps), steps)
	}
	if !steps[2].runnable() || steps[2].Command != "exit 7" {
		t.Errorf("step 2 = %+v, want the command under the new subsection still scored", steps[2])
	}
}

// Tab-indented sub-bullets nest like space-indented ones.
func TestParsePlanVerificationNestedWithTabs(t *testing.T) {
	steps := parsePlanVerification("## Verification\n- Blackbox:\n\t- Start the app: npm start\n").Steps
	if len(steps) != 2 {
		t.Fatalf("got %d steps %+v, want 2", len(steps), steps)
	}
	if steps[1].runnable() {
		t.Errorf("step 1 = %+v, want it skipped as part of the Blackbox steps", steps[1])
	}
}

// The cap dropping EVERY command is the same gap as the cap dropping one, and
// the first cut read it as notRun — "there was nothing to measure" — which
// enforcement ignores by design. A section that named commands the harness
// never ran is incomplete.
func TestRunPlanVerificationCapDroppingEveryCommandIsIncomplete(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n"+
		strings.Repeat("- Blackbox: start the app and click around\n", verifyMaxSteps)+
		"- Build: exit 7\n")

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status != verificationIncomplete {
		t.Fatalf("status = %q, want %q — the section named a command the cap dropped", v.Status, verificationIncomplete)
	}
	if !v.unmet() {
		t.Error("unmet() = false, want true — enforcement must be able to act on a section that went unmeasured")
	}
	if !strings.Contains(v.Reason, "not run") {
		t.Errorf("reason = %q, want it to say the rest were not run", v.Reason)
	}
}

// The per-command timeout bounds one command; without a budget for the pass a
// plan naming a dozen slow ones spends hours after the agent's turn, with the
// final push and the termination blob behind it.
func TestRunPlanVerificationPassBudgetLeavesAGap(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: true\n- Test: sleep 30\n- Lint: true\n")

	// Per-command timeout far above the budget, so what stops the pass is
	// the budget and nothing else.
	v := runPlanBudget(context.Background(), dir, repo, time.Minute, 400*time.Millisecond, newRedactor())

	if v.Status != verificationIncomplete {
		t.Fatalf("status = %q, want %q", v.Status, verificationIncomplete)
	}
	if !strings.Contains(v.Reason, "budget") {
		t.Errorf("reason = %q, want it to name the pass budget", v.Reason)
	}
	if len(v.Commands) != 3 {
		t.Fatalf("got %d commands %+v, want 3", len(v.Commands), v.Commands)
	}
	if v.Commands[0].Status != verifyStepPassed {
		t.Errorf("Build = %+v, want it recorded as it exited", v.Commands[0])
	}
	// The budget is the harness running out of its own clock, not the
	// command failing to exit: recorded as a gap, never as a timeout,
	// which settle would count as a measured failure.
	for _, i := range []int{1, 2} {
		if v.Commands[i].Status != verifyStepAborted {
			t.Errorf("command %d = %+v, want %q", i, v.Commands[i], verifyStepAborted)
		}
		if !strings.Contains(v.Commands[i].Reason, "budget") {
			t.Errorf("command %d reason = %q, want it to name the budget", i, v.Commands[i].Reason)
		}
	}
}

// The agent appends its handoff section as its last act — the verify skill
// makes it mandatory, after the commit of the work, and #241 reads it straight
// from the worktree for that reason. Counting it as uncommitted input would
// make every clean verify stage report incomplete over a file no build
// compiles.
func TestRunPlanVerificationIgnoresTheUncommittedHandoff(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: true\n")
	if err := os.MkdirAll(filepath.Join(dir, ".konveyor"), 0o755); err != nil {
		t.Fatalf("mkdir .konveyor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, handoffPath), []byte("## Verify\n- Status: passed\n"), 0o644); err != nil {
		t.Fatalf("write handoff: %v", err)
	}

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status != verificationPassed {
		t.Fatalf("status = %q (%s), want %q", v.Status, v.Reason, verificationPassed)
	}
}

// The exemption is by exact path: anything else the agent leaves under
// .konveyor/ counts like any other uncommitted file.
func TestRunPlanVerificationCountsOtherKonveyorFiles(t *testing.T) {
	requireShell(t)
	dir, repo := writePlan(t, "## Verification\n- Build: true\n")
	if err := os.MkdirAll(filepath.Join(dir, ".konveyor"), 0o755); err != nil {
		t.Fatalf("mkdir .konveyor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".konveyor/scratch.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatalf("write scratch: %v", err)
	}

	v := runPlan(context.Background(), dir, repo, time.Minute, newRedactor())

	if v.Status != verificationIncomplete {
		t.Fatalf("status = %q, want %q", v.Status, verificationIncomplete)
	}
	if !strings.Contains(v.Reason, "scratch.json") {
		t.Errorf("reason = %q, want it to name the uncommitted file", v.Reason)
	}
}

// verification.reason survives to the last rung of the termination blob's trim
// ladder, so a git error quoting a credentialed remote must not travel in it.
func TestIncompleteRedactsItsReason(t *testing.T) {
	red := &redactor{secrets: []string{"ghp_supersecrettoken"}}

	v := incomplete(red, "resolve branch %s: %v", "main",
		errors.New("remote https://ghp_supersecrettoken@github.com/o/r.git not found"))

	if strings.Contains(v.Reason, "ghp_supersecrettoken") {
		t.Errorf("reason = %q, want the secret redacted", v.Reason)
	}
}

// The pod log is the only copy of a failing command's output that outlives the
// pod, and the interesting part of a build's output is where it stopped.
func TestClipVerifyTailKeepsTheEnd(t *testing.T) {
	output := strings.Repeat("progress\n", 500) + "ERROR: 45 problems"

	got := clipVerifyTail(output, 40)

	if !strings.Contains(got, "ERROR: 45 problems") {
		t.Errorf("clipVerifyTail = %q, want the end of the output", got)
	}
	if len([]rune(got)) > 40 {
		t.Errorf("clipVerifyTail returned %d runes, want at most 40", len([]rune(got)))
	}
}
