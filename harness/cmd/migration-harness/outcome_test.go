package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/konveyor/migration-harness/internal/git"

	"github.com/konveyor/migration-harness/internal/acp"
)

func TestOutcomeExitCode(t *testing.T) {
	cases := []struct {
		o    outcome
		want int
	}{
		{outcomeSucceeded, 0},
		{outcomeFailed, 1},
		{outcomeLimitReached, 2},
		{outcomeRefused, 3},
	}
	for _, c := range cases {
		if got := c.o.exitCode(); got != c.want {
			t.Errorf("%v.exitCode() = %d, want %d", c.o, got, c.want)
		}
	}
}

func TestOutcomeString(t *testing.T) {
	// The strings are the termination blob's outcome vocabulary, read by
	// the Konveyor UI — a rename is a contract change.
	cases := map[outcome]string{
		outcomeSucceeded:    "succeeded",
		outcomeFailed:       "failed",
		outcomeLimitReached: "limitReached",
		outcomeRefused:      "refused",
	}
	for o, want := range cases {
		if got := o.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", int(o), got, want)
		}
	}
}

func TestClassifyOutcome(t *testing.T) {
	cases := []struct {
		name           string
		result         *acp.PromptResult
		err            error
		nativeMaxTurns int
		providerError  bool
		wantOut        outcome
		wantLimit      limitKind
	}{
		{
			// #231: goose renders a refused model call as prose and ends
			// the turn with end_turn; with no turn used nothing happened.
			name:          "provider error before any turn is a failure",
			result:        &acp.PromptResult{StopReason: "end_turn", TurnsUsed: 0},
			providerError: true,
			wantOut:       outcomeFailed,
			wantLimit:     limitNone,
		},
		{
			name:          "provider error after real work keeps the turn's outcome",
			result:        &acp.PromptResult{StopReason: "end_turn", TurnsUsed: 7},
			providerError: true,
			wantOut:       outcomeSucceeded,
			wantLimit:     limitNone,
		},
		{
			name:           "provider error at the native limit is still limitReached",
			result:         &acp.PromptResult{StopReason: "end_turn", TurnsUsed: 34},
			nativeMaxTurns: 34,
			providerError:  true,
			wantOut:        outcomeLimitReached,
			wantLimit:      limitMaxTurns,
		},
		{
			name:      "error is a failure",
			result:    nil,
			err:       errors.New("boom"),
			wantOut:   outcomeFailed,
			wantLimit: limitNone,
		},
		{
			name:      "natural completion succeeds",
			result:    &acp.PromptResult{StopReason: "end_turn"},
			wantOut:   outcomeSucceeded,
			wantLimit: limitNone,
		},
		{
			name:      "native turn limit is limitReached/maxTurns",
			result:    &acp.PromptResult{StopReason: "max_turn_requests"},
			wantOut:   outcomeLimitReached,
			wantLimit: limitMaxTurns,
		},
		{
			name:      "harness-triggered cost cancel is limitReached/maxCost",
			result:    &acp.PromptResult{StopReason: "cancelled", CostLimitReached: true},
			wantOut:   outcomeLimitReached,
			wantLimit: limitMaxCost,
		},
		{
			name:      "viewer cancel (no cost trigger) is a failure",
			result:    &acp.PromptResult{StopReason: "cancelled", CostLimitReached: false},
			wantOut:   outcomeFailed,
			wantLimit: limitNone,
		},
		{
			// Live-tested against goose 1.36.0 + Vertex AI: hitting
			// GOOSE_MAX_TURNS does not produce a graceful stopReason — the
			// websocket connection drops instead. TurnsUsed reaching the
			// configured native ceiling plus the abrupt disconnect is the
			// best available signal that the native limit fired.
			name:           "connection lost with TurnsUsed == nativeMaxTurns is limitReached/maxTurns",
			result:         &acp.PromptResult{TurnsUsed: 9},
			err:            acp.ErrConnectionLost,
			nativeMaxTurns: 9,
			wantOut:        outcomeLimitReached,
			wantLimit:      limitMaxTurns,
		},
		{
			// A transient disconnect before the native ceiling is reached
			// must not be misclassified as a turn limit — it is a genuine
			// failure (network blip, pod restart, etc.).
			name:           "connection lost with TurnsUsed < nativeMaxTurns is a genuine failure",
			result:         &acp.PromptResult{TurnsUsed: 9},
			err:            acp.ErrConnectionLost,
			nativeMaxTurns: 170,
			wantOut:        outcomeFailed,
			wantLimit:      limitNone,
		},
		{
			// nativeMaxTurns == 0 means maxTurns was not configured; an
			// abrupt disconnect with no ceiling to compare against must not
			// be mistaken for a limit.
			name:           "connection lost with nativeMaxTurns unset (0) is a genuine failure",
			result:         &acp.PromptResult{TurnsUsed: 9},
			err:            acp.ErrConnectionLost,
			nativeMaxTurns: 0,
			wantOut:        outcomeFailed,
			wantLimit:      limitNone,
		},
		{
			name:      "connection lost before any turn ran is a genuine failure",
			result:    &acp.PromptResult{TurnsUsed: 0},
			err:       acp.ErrConnectionLost,
			wantOut:   outcomeFailed,
			wantLimit: limitNone,
		},
		{
			name:      "connection lost with nil result is a genuine failure",
			result:    nil,
			err:       acp.ErrConnectionLost,
			wantOut:   outcomeFailed,
			wantLimit: limitNone,
		},
		{
			// Live-tested against goose 1.36.0 + Vertex AI: goose reports a
			// clean "end_turn" even when it silently truncated the task at
			// its native GOOSE_MAX_TURNS ceiling — stopReason alone cannot
			// tell "genuinely done" apart from "cut off by the limit."
			// TurnsUsed reaching the configured native ceiling is the only
			// reliable signal available.
			name:           "graceful end_turn that exactly used the native ceiling is limitReached/maxTurns",
			result:         &acp.PromptResult{StopReason: "end_turn", TurnsUsed: 2},
			nativeMaxTurns: 2,
			wantOut:        outcomeLimitReached,
			wantLimit:      limitMaxTurns,
		},
		{
			name:           "graceful end_turn well under the native ceiling succeeds",
			result:         &acp.PromptResult{StopReason: "end_turn", TurnsUsed: 3},
			nativeMaxTurns: 170,
			wantOut:        outcomeSucceeded,
			wantLimit:      limitNone,
		},
		{
			name:           "nativeMaxTurns unset (0) never triggers the ceiling check",
			result:         &acp.PromptResult{StopReason: "end_turn", TurnsUsed: 0},
			nativeMaxTurns: 0,
			wantOut:        outcomeSucceeded,
			wantLimit:      limitNone,
		},
		{
			name:           "cost limit reached but clean end_turn before cancel succeeds with limitMaxCost",
			result:         &acp.PromptResult{StopReason: "end_turn", CostLimitReached: true},
			nativeMaxTurns: 0,
			wantOut:        outcomeSucceeded,
			wantLimit:      limitMaxCost,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotOut, gotLimit := classifyOutcome(c.result, c.err, c.nativeMaxTurns, c.providerError)
			if gotOut != c.wantOut || gotLimit != c.wantLimit {
				t.Errorf("classifyOutcome() = (%v, %v), want (%v, %v)", gotOut, gotLimit, c.wantOut, c.wantLimit)
			}
		})
	}
}

func TestCombineUsageNoHandoff(t *testing.T) {
	primary := &acp.PromptResult{TurnsUsed: 5, Cost: 2.5, ContextUsed: 1000, ContextSize: 200000}
	got := combineUsage(primary, nil)
	want := usage{TurnsUsed: 5, Cost: 2.5, ContextUsed: 1000, ContextSize: 200000}
	if got != want {
		t.Errorf("combineUsage() = %+v, want %+v", got, want)
	}
}

func TestCombineUsageAddsTurnsAndTakesMaxCost(t *testing.T) {
	primary := &acp.PromptResult{TurnsUsed: 5, Cost: 8.5}
	handoff := &acp.PromptResult{TurnsUsed: 2, Cost: 8.5} // cumulative — same or higher than primary's
	got := combineUsage(primary, handoff)
	if got.TurnsUsed != 7 {
		t.Errorf("TurnsUsed = %d, want 7 (additive)", got.TurnsUsed)
	}
	if got.Cost != 8.5 {
		t.Errorf("Cost = %v, want 8.5 (max, not sum)", got.Cost)
	}
}

func TestCombineUsageHandoffContextOverridesWhenReported(t *testing.T) {
	primary := &acp.PromptResult{ContextUsed: 1000, ContextSize: 200000}
	handoff := &acp.PromptResult{ContextUsed: 1200, ContextSize: 200000}
	got := combineUsage(primary, handoff)
	if got.ContextUsed != 1200 {
		t.Errorf("ContextUsed = %d, want 1200 (handoff's snapshot wins)", got.ContextUsed)
	}
}

func TestCombineUsageFallsBackToPrimaryWhenHandoffReportsNoContext(t *testing.T) {
	primary := &acp.PromptResult{ContextUsed: 1000, ContextSize: 200000}
	handoff := &acp.PromptResult{} // handoff prompt was too small to trigger a usage_update
	got := combineUsage(primary, handoff)
	if got.ContextUsed != 1000 || got.ContextSize != 200000 {
		t.Errorf("expected fallback to primary's snapshot, got %+v", got)
	}
}

func TestWriteTerminationLogRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")
	term := terminationBlob{
		ExitCode:     2,
		Outcome:      "limitReached",
		LimitReached: "maxTurns",
		StopReason:   "max_turn_requests",
		Usage:        &usage{TurnsUsed: 170, Cost: 8.5},
	}
	writeTerminationLog(path, term)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var got terminationBlob
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.ExitCode != term.ExitCode || got.Outcome != term.Outcome ||
		got.LimitReached != term.LimitReached || got.StopReason != term.StopReason {
		t.Errorf("round trip mismatch: got %+v, want %+v", got, term)
	}
	if got.Usage == nil || *got.Usage != *term.Usage {
		t.Errorf("usage round trip mismatch: got %+v, want %+v", got.Usage, term.Usage)
	}
}

func TestWriteTerminationLogRefusedBlob(t *testing.T) {
	// The refused blob (#241): exit 3, the handoff's status word, and the
	// reason in stopReason where the UI reads free text from.
	path := filepath.Join(t.TempDir(), "termination-log")
	term := terminationBlob{
		ExitCode:      outcomeRefused.exitCode(),
		Outcome:       outcomeRefused.String(),
		HandoffStatus: "failed",
		StopReason:    "handoff: docs/plan.md not found",
		Usage:         &usage{TurnsUsed: 3},
	}
	writeTerminationLog(path, term)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["exitCode"] != float64(3) || got["outcome"] != "refused" ||
		got["handoffStatus"] != "failed" || got["stopReason"] != "handoff: docs/plan.md not found" {
		t.Errorf("refused blob = %s", data)
	}
	if _, present := got["limitReached"]; present {
		t.Errorf("limitReached should be omitted when empty: %s", data)
	}
}

func TestWriteTerminationLogHandlesLargeBlob(t *testing.T) {
	// Proves writeTerminationLog writes intact when between warning threshold and hard limit.
	path := filepath.Join(t.TempDir(), "termination-log")
	large := strings.Repeat("x", terminationLogSizeWarning+100)
	term := terminationBlob{ExitCode: 1, Outcome: "failed", StopReason: large}
	writeTerminationLog(path, term)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var got terminationBlob
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.StopReason != large {
		t.Error("large blob under 4096 was not written intact")
	}
}

func TestWriteTerminationLogRetainsMavenProxyWarningWhenTrimming(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")
	warning := "Maven proxy configuration skipped: unsupported exclusion format " + strings.Repeat("x", maxTerminationLogBytes+500)
	writeTerminationLog(path, terminationBlob{
		ExitCode: 1, Outcome: "failed", MavenProxyWarning: warning,
	})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > maxTerminationLogBytes {
		t.Fatalf("termination data exceeds kubelet limit: %d", len(data))
	}
	var got terminationBlob
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.MavenProxyWarning == "" || !strings.HasPrefix(warning, got.MavenProxyWarning) || got.ExitCode != 1 || got.Outcome != "failed" {
		t.Errorf("minimal termination data lost warning or outcome: %+v", got)
	}
}

func TestWriteTerminationLogBoundsOversizedBlob(t *testing.T) {
	// Proves writeTerminationLog guarantees valid JSON <= 4096 bytes when blob exceeds ceiling.
	path := filepath.Join(t.TempDir(), "termination-log")
	oversized := strings.Repeat("x", maxTerminationLogBytes+500)
	term := terminationBlob{
		ExitCode:     2,
		Outcome:      "limitReached",
		LimitReached: "maxTurns",
		StopReason:   oversized,
		Usage:        &usage{TurnsUsed: 170},
	}
	writeTerminationLog(path, term)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(data) > maxTerminationLogBytes {
		t.Fatalf("blob size = %d, exceeds max %d", len(data), maxTerminationLogBytes)
	}
	var got terminationBlob
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal trimmed blob: %v", err)
	}
	if got.ExitCode != 2 || got.Outcome != "limitReached" || got.LimitReached != "maxTurns" {
		t.Errorf("critical fields lost during trim: got %+v", got)
	}
}

// TestWriteTerminationLogCarriesThePushRecord is the shape a consumer of
// status.terminationData reads (#129): a succeeded run that changed
// nothing and one that pushed a fix are no longer the same blob.
func TestWriteTerminationLogCarriesThePushRecord(t *testing.T) {
	read := func(push *pushReport) map[string]any {
		t.Helper()
		path := filepath.Join(t.TempDir(), "termination-log")
		writeTerminationLog(path, terminationBlob{
			ExitCode: 0, Outcome: outcomeSucceeded.String(), StopReason: "end_turn", Push: push,
		})
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read back: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return got
	}

	fixed, _ := read(recordPush("fix-1", "base", finalPush{
		outcome: git.PushAdvanced, landed: 1, tip: "tip", commits: 2,
	}, nil))["push"].(map[string]any)
	if fixed["status"] != "pushed" || fixed["branch"] != "fix-1" || fixed["base"] != "base" ||
		fixed["commit"] != "tip" || fixed["commits"] != float64(2) {
		t.Errorf("push section of a run that pushed = %v", fixed)
	}

	noop, _ := read(recordPush("fix-1", "base", finalPush{outcome: git.PushSkipped}, nil))["push"].(map[string]any)
	if noop["status"] != "noChanges" || noop["commits"] != float64(0) {
		t.Errorf("push section of a run that changed nothing = %v", noop)
	}
	if _, ok := noop["commit"]; ok {
		t.Errorf("a run that changed nothing names a pushed commit: %v", noop)
	}

	// A run that never reached its push says nothing, and nothing is not
	// "nothing was pushed".
	if push, ok := read(nil)["push"]; ok {
		t.Errorf("a blob without a push record published push=%v, want the key absent", push)
	}
}

// TestWriteTerminationLogKeepsThePushVerdictWhenTrimming: an oversized
// blob sheds context, never the answer to "did this run push anything".
func TestWriteTerminationLogKeepsThePushVerdictWhenTrimming(t *testing.T) {
	push := &pushReport{
		Status: pushPushed, Branch: "fix-1", Base: "base", Commit: "tip", Commits: intPtr(3),
	}
	read := func(term terminationBlob) terminationBlob {
		t.Helper()
		path := filepath.Join(t.TempDir(), "termination-log")
		writeTerminationLog(path, term)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read back: %v", err)
		}
		if len(data) > maxTerminationLogBytes {
			t.Fatalf("blob size = %d, exceeds max %d", len(data), maxTerminationLogBytes)
		}
		var got terminationBlob
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("unmarshal trimmed blob: %v", err)
		}
		return got
	}
	kept := func(t *testing.T, got *pushReport) {
		t.Helper()
		if got == nil {
			t.Fatal("the push record was dropped, which reads as a run that never pushed")
		}
		if got.Status != pushPushed || got.Commit != "tip" || got.Commits == nil || *got.Commits != 3 {
			t.Errorf("push verdict lost during trim: %+v", got)
		}
	}

	t.Run("a long stop reason is cut and the whole record stays", func(t *testing.T) {
		got := read(terminationBlob{
			ExitCode: 1, Outcome: "failed", Push: push,
			StopReason: strings.Repeat("x", maxTerminationLogBytes+500),
		})
		kept(t, got.Push)
		if got.Push.Branch != "fix-1" || got.Push.Base != "base" {
			t.Errorf("trimming the stop reason should not cost the record its context: %+v", got.Push)
		}
	})

	t.Run("the minimal blob keeps the verdict", func(t *testing.T) {
		got := read(terminationBlob{
			ExitCode: 1, Outcome: "failed", Push: push,
			MavenProxyWarning: strings.Repeat("x", maxTerminationLogBytes+500),
		})
		kept(t, got.Push)
		if got.Push.Branch != "" || got.Push.Base != "" {
			t.Errorf("the minimal blob kept context it is meant to shed: %+v", got.Push)
		}
	})

	t.Run("the last resort drops verification and keeps the verdict", func(t *testing.T) {
		got := read(terminationBlob{
			ExitCode: 0, Outcome: "succeeded", Push: push,
			Verification: &verification{
				Status: verificationFailed, Reason: strings.Repeat("x", maxTerminationLogBytes+500),
			},
		})
		kept(t, got.Push)
		if got.Verification != nil {
			t.Errorf("an oversized verification verdict should have been dropped: %+v", got.Verification)
		}
	})
}

func TestWriteTerminationLogTrimsStopReasonOnRuneBoundary(t *testing.T) {
	// "世" is 3 bytes; a run of them straddles the 200-byte trim point so a
	// naive byte-slice truncation would leave a partial (invalid) rune,
	// which json.Marshal would silently replace with U+FFFD.
	path := filepath.Join(t.TempDir(), "termination-log")
	term := terminationBlob{
		ExitCode:   1,
		Outcome:    "failed",
		StopReason: strings.Repeat("世", 100) + strings.Repeat("x", maxTerminationLogBytes),
	}
	writeTerminationLog(path, term)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !utf8.Valid(data) {
		t.Fatalf("trimmed termination log is not valid UTF-8: %q", data)
	}
	var got terminationBlob
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal trimmed blob: %v", err)
	}
	if strings.Contains(got.StopReason, "�") {
		t.Errorf("StopReason contains the UTF-8 replacement character: %q", got.StopReason)
	}
}

func TestTerminationLogPathOverride(t *testing.T) {
	t.Setenv("HARNESS_TERMINATION_LOG_PATH", "/tmp/custom-termination-log")
	if got := terminationLogPath(); got != "/tmp/custom-termination-log" {
		t.Errorf("terminationLogPath() = %q, want override", got)
	}
}

func TestTerminationLogPathDefault(t *testing.T) {
	os.Unsetenv("HARNESS_TERMINATION_LOG_PATH")
	if got := terminationLogPath(); got != defaultTerminationLogPath {
		t.Errorf("terminationLogPath() = %q, want %q", got, defaultTerminationLogPath)
	}
}

func TestExecuteErrorTerminationBlobIsValidJSON(t *testing.T) {
	// A raw error string (e.g. a quoted path or a `%` from a format verb)
	// must not corrupt the termination log's JSON shape (issue #189).
	err := errors.New(`source repository "https://svn.example/repo" uses SCM kind "subversion"`)
	blob := executeErrorTerminationBlob(err, 1)

	data, marshalErr := json.Marshal(blob)
	if marshalErr != nil {
		t.Fatalf("marshal: %v", marshalErr)
	}
	var got terminationBlob
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("termination log is not valid JSON: %v (data: %s)", err, data)
	}
	if got.ExitCode != 1 {
		t.Errorf("ExitCode = %d, want 1", got.ExitCode)
	}
	if got.Outcome != outcomeFailed.String() {
		t.Errorf("Outcome = %q, want %q", got.Outcome, outcomeFailed.String())
	}
	if got.StopReason != err.Error() {
		t.Errorf("StopReason = %q, want %q", got.StopReason, err.Error())
	}
}

func TestExecuteErrorTerminationBlobUsesGivenExitCode(t *testing.T) {
	// exitCode may already be non-zero (e.g. runCmd's RunE set it via a
	// runStage exit-code contract violation before returning an error) —
	// the blob must preserve it rather than always assuming 1.
	blob := executeErrorTerminationBlob(errors.New("boom"), 2)
	if blob.ExitCode != 2 {
		t.Errorf("ExitCode = %d, want 2", blob.ExitCode)
	}
}

func TestProviderErrorSummary(t *testing.T) {
	long := strings.Repeat("x", providerErrorSummaryLen+50)
	retry := "\n\nPlease retry if you think this is a transient or recoverable error."
	// The shape of #231's line (request ids zeroed): goose renders the AWS
	// SDK error with Debug formatting, which puts the reason past rune 160.
	bedrock := `Ran into this error: Server error: Failed to call Bedrock: Unhandled(Unhandled { source: ErrorMetadata { code: Some("UnrecognizedClientException"), message: Some("The security token included in the request is invalid."), extras: Some({"aws_request_id": "00000000-0000-0000-0000-000000000000"}) }, meta: ErrorMetadata { code: Some("UnrecognizedClientException"), message: Some("The security token included in the request is invalid."), extras: Some({"aws_request_id": "00000000-0000-0000-0000-000000000000"}) } }).`
	cases := []struct{ in, want string }{
		{"Ran into this error: Server error: Failed to call Bedrock: UnrecognizedClientException\n\nPlease retry if you think this is transient.", "Ran into this error: Server error: Failed to call Bedrock: UnrecognizedClientException"},
		{bedrock + retry, bedrock},
		// Narration streamed ahead of the failure, in the same message or an
		// earlier one (FinalMessage joins them), is not the error.
		{"Here is the plan:\n1. Update pom.xml\nRan into this error: ThrottlingException." + retry, "Ran into this error: ThrottlingException."},
		{"Done with the first file.\nRan into this error: 503." + retry, "Ran into this error: 503."},
		{"Here is the plan:\nConnection reset by peer\n\nPlease resend your message to try again.", "Connection reset by peer"},
		{"\n\n  The provider refused this request.  \n", "The provider refused this request."},
		{long, strings.Repeat("x", providerErrorSummaryLen-1) + "…"},
		{"", ""},
	}
	for _, c := range cases {
		if got := providerErrorSummary(c.in); got != c.want {
			t.Errorf("providerErrorSummary(%q) = %q, want %q", c.in[:min(len(c.in), 40)], got, c.want)
		}
	}
}

func TestGitWriteAccessErrorNoCredential(t *testing.T) {
	cred := &git.Credentials{
		RepoURL: "https://github.com/konveyor/migration-1790082780",
		Branch:  "migration-1790082780",
	}

	got := gitWriteAccessError(cred).Error()
	want := "git write access: no write access to https://github.com/konveyor/migration-1790082780 " +
		"for branch migration-1790082780: the application has no source credential " +
		"(attach a Source Control credential with push access to the application in the Hub)"
	if got != want {
		t.Errorf("stop reason =\n%q\nwant\n%q", got, want)
	}
}

func TestGitWriteAccessErrorCredentialCannotPush(t *testing.T) {
	cred := &git.Credentials{
		RepoURL:      "https://github.com/konveyor/migration-1790082780",
		Branch:       "migration-1790082780",
		IdentityName: "github-readonly",
		Username:     "x-access-token",
		Token:        "s3cret",
	}

	got := gitWriteAccessError(cred).Error()
	want := "git write access: no write access to https://github.com/konveyor/migration-1790082780 " +
		`with credential "github-readonly": the token can read but not push`
	if got != want {
		t.Errorf("stop reason =\n%q\nwant\n%q", got, want)
	}
	if strings.Contains(got, cred.Token) {
		t.Error("the stop reason must name the identity, never its secret")
	}
}

// The prefix is a contract with the UI (konveyor/tackle2-ui#3616): it has
// to reach terminationData.stopReason intact, which means surviving
// runStage's deferred blob writer and the kubelet-size trim inside it.
func TestGitWriteAccessPrefixReachesTerminationLog(t *testing.T) {
	cred := &git.Credentials{
		RepoURL: "https://github.com/konveyor/migration-1790082780",
		Branch:  "migration-1790082780",
	}
	err := gitWriteAccessError(cred)

	// Exactly what runStage's deferred writer does for a setup failure
	// that returns before any prompt outcome is recorded.
	term := terminationBlob{ExitCode: 1, Outcome: outcomeFailed.String()}
	if err != nil && term.StopReason == "" {
		term.StopReason = err.Error()
	}
	path := filepath.Join(t.TempDir(), "termination-log")
	writeTerminationLog(path, term)

	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("read termination log: %v", readErr)
	}
	var got terminationBlob
	if unmarshalErr := json.Unmarshal(data, &got); unmarshalErr != nil {
		t.Fatalf("termination log is not valid JSON: %v (data: %s)", unmarshalErr, data)
	}
	if got.ExitCode != 1 || got.Outcome != outcomeFailed.String() {
		t.Errorf("termination blob = %+v, want ExitCode=1, Outcome=%q", got, outcomeFailed.String())
	}
	if !strings.HasPrefix(got.StopReason, gitWriteAccessPrefix) {
		t.Errorf("stopReason = %q, want it to start with %q", got.StopReason, gitWriteAccessPrefix)
	}
	if got.StopReason != err.Error() {
		t.Errorf("stopReason = %q, want the pre-flight error preserved: %q", got.StopReason, err.Error())
	}
}

func TestGitWriteAccessPrefixIsVerbatim(t *testing.T) {
	// The UI keys off this literal; a reword silently breaks it.
	if gitWriteAccessPrefix != "git write access:" {
		t.Errorf("gitWriteAccessPrefix = %q, want %q", gitWriteAccessPrefix, "git write access:")
	}
}

// --- promptFailureDetail (#323) ---

func rpcPromptError(code int, data string) error {
	e := &acp.RPCError{Code: code, Message: "Authentication required"}
	if data != "" {
		e.Data = json.RawMessage(data)
	}
	return fmt.Errorf("prompt error %d: %w", code, e)
}

func TestPromptFailureDetailNoError(t *testing.T) {
	called := false
	got := promptFailureDetail(nil, newRedactor(), func() string {
		called = true
		return "ERROR goose: something"
	})
	if got != "" {
		t.Errorf("promptFailureDetail(nil) = %q, want \"\"", got)
	}
	if called {
		t.Error("goose's stdio was read for a call that did not fail")
	}
}

// goose sent the cause in the error's data field, so the error already
// says why and nothing should pay the wait on goose's stdio (#170).
func TestPromptFailureDetailKeepsTheErrorsOwnData(t *testing.T) {
	called := false
	got := promptFailureDetail(rpcPromptError(-32603, `"Error getting agent reply: Provider not set"`),
		newRedactor(), func() string {
			called = true
			return "ERROR goose: a line nobody should need"
		})
	if !strings.Contains(got, "Provider not set") {
		t.Errorf("promptFailureDetail = %q, want it to carry the error's data", got)
	}
	if called {
		t.Error("goose's stdio was read although the error carried its own cause")
	}
	if strings.Contains(got, "nobody should need") {
		t.Errorf("promptFailureDetail = %q, want the error's own data to stand alone", got)
	}
}

// The #323 case: -32000 "Authentication required" with no data, and the
// provider's real sentence only on goose's stdio.
func TestPromptFailureDetailRecoversTheProvidersSentence(t *testing.T) {
	line := "ERROR goose::providers::bedrock: AccessDeniedException: User: " +
		"arn:aws:iam::123456789012:user/agentic is not authorized to perform " +
		"bedrock:InvokeModelWithResponseStream on the inference profile us.anthropic.claude-sonnet-4-5"
	got := promptFailureDetail(rpcPromptError(-32000, ""), newRedactor(), func() string { return line })

	if !strings.Contains(got, "Authentication required") {
		t.Errorf("promptFailureDetail = %q, want it to keep what the error said", got)
	}
	for _, want := range []string{"AccessDeniedException", "not authorized", "bedrock:InvokeModelWithResponseStream"} {
		if !strings.Contains(got, want) {
			t.Errorf("promptFailureDetail = %q, want it to name %q", got, want)
		}
	}
}

func TestPromptFailureDetailWhenGooseLoggedNothing(t *testing.T) {
	got := promptFailureDetail(rpcPromptError(-32000, ""), newRedactor(), func() string { return "" })
	if got != "prompt error -32000: Authentication required" {
		t.Errorf("promptFailureDetail = %q, want the error's own text alone", got)
	}
}

func TestPromptFailureDetailWithoutALookup(t *testing.T) {
	got := promptFailureDetail(rpcPromptError(-32000, ""), newRedactor(), nil)
	if got != "prompt error -32000: Authentication required" {
		t.Errorf("promptFailureDetail = %q, want the error's own text alone", got)
	}
}

// A dropped connection carries no data either, and goose logs why it
// died on the same stdio.
func TestPromptFailureDetailConsultsGooseForANonRPCError(t *testing.T) {
	got := promptFailureDetail(fmt.Errorf("send prompt: %w", acp.ErrConnectionLost), newRedactor(),
		func() string { return "ERROR goose: provider stream closed by peer" })
	if !strings.Contains(got, "provider stream closed by peer") {
		t.Errorf("promptFailureDetail = %q, want goose's own reason appended", got)
	}
}

// Whatever goose logged goes to the AgentRun's status and the
// termination log, so it is redacted on the way like every other path.
func TestPromptFailureDetailRedactsTheGooseLine(t *testing.T) {
	const secret = "aws-secret-access-key-value-0123456789"
	got := promptFailureDetail(rpcPromptError(-32000, ""), newRedactor(secret),
		func() string { return "ERROR goose: rejected credential " + secret + " for bedrock" })
	if strings.Contains(got, secret) {
		t.Errorf("promptFailureDetail = %q, want the credential redacted", got)
	}
	if !strings.Contains(got, "[redacted]") {
		t.Errorf("promptFailureDetail = %q, want the redaction marker", got)
	}
}

// providerErrorSummary cuts the line for display, and it is the only
// thing bounding what reaches a 4096-byte termination log from here.
func TestPromptFailureDetailBoundsAnEnormousGooseLine(t *testing.T) {
	got := promptFailureDetail(rpcPromptError(-32000, ""), newRedactor(),
		func() string { return "ERROR goose: " + strings.Repeat("x", 10_000) })
	if n := utf8.RuneCountInString(got); n > providerErrorSummaryLen+100 {
		t.Errorf("promptFailureDetail is %d runes, want it cut near %d", n, providerErrorSummaryLen)
	}
}

func TestCostCeilingStatus(t *testing.T) {
	reported := &acp.PromptResult{CostReported: true}
	silent := &acp.PromptResult{}
	tests := []struct {
		name    string
		maxCost float64
		primary *acp.PromptResult
		handoff *acp.PromptResult
		want    string
	}{
		{name: "no ceiling configured", maxCost: 0, primary: silent, want: ""},
		{name: "no prompt result to judge by", maxCost: 1, primary: nil, want: ""},
		{name: "cost reported on the primary prompt", maxCost: 1, primary: reported, want: costCeilingEnforced},
		{name: "cost reported only on the handoff", maxCost: 1, primary: silent, handoff: reported, want: costCeilingEnforced},
		{name: "no cost on the primary prompt", maxCost: 1, primary: silent, want: costCeilingUnenforced},
		{name: "no cost on either prompt", maxCost: 1, primary: silent, handoff: silent, want: costCeilingUnenforced},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := costCeilingStatus(tc.maxCost, tc.primary, tc.handoff); got != tc.want {
				t.Errorf("costCeilingStatus = %q, want %q", got, tc.want)
			}
		})
	}
}

// An unenforced ceiling must survive the last-resort trim: losing it would
// put the run back to saying nothing about a ceiling that did nothing.
func TestWriteTerminationLogKeepsCostCeilingWhenTrimming(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")
	writeTerminationLog(path, terminationBlob{
		ExitCode:          0,
		Outcome:           "succeeded",
		MavenProxyWarning: strings.Repeat("x", maxTerminationLogBytes+500),
		CostCeiling:       costCeilingUnenforced,
	})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > maxTerminationLogBytes {
		t.Fatalf("termination data exceeds kubelet limit: %d", len(data))
	}
	var got terminationBlob
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.CostCeiling != costCeilingUnenforced {
		t.Errorf("CostCeiling = %q, want %q", got.CostCeiling, costCeilingUnenforced)
	}
}
