package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/konveyor/migration-harness/internal/acp"
	"github.com/konveyor/migration-harness/internal/git"
	"github.com/konveyor/migration-harness/internal/logging"
	"github.com/konveyor/migration-harness/internal/supervisor"
)

// gitWriteAccessPrefix opens the stop reason of every run stopped by the
// push pre-flight (#247). The UI matches this exact string to recognise
// the failure class and link the viewer to the credentials page
// (konveyor/tackle2-ui#3616), so it is a contract with that UI, not a
// label: do not reword it.
const gitWriteAccessPrefix = "git write access:"

// gitWriteAccessError is the error the pre-flight fails the run with —
// returned from runStage, so runStage's deferred writer puts it in the
// termination blob's stopReason like any other setup failure.
//
// The two cases are deliberately distinct. Nothing attached to the
// application at all is the common mistake and needs different words
// from a credential that resolved but cannot push: a Source Control
// credential existing in the Hub is not the same as one the application
// can push with, and #247 was reported by someone who burned three runs
// on exactly that difference.
func gitWriteAccessError(cred *git.Credentials) error {
	if cred.IdentityName == "" {
		return fmt.Errorf(
			"%s no write access to %s for branch %s: the application has no source credential "+
				"(attach a Source Control credential with push access to the application in the Hub)",
			gitWriteAccessPrefix, cred.RepoURL, cred.Branch)
	}
	return fmt.Errorf("%s no write access to %s with credential %q: the token can read but not push",
		gitWriteAccessPrefix, cred.RepoURL, cred.IdentityName)
}

// outcome is the result of a stage, per the harness exit-code contract
// (ADR 0011, extended by ADR 0018): what the primary prompt earned, then
// what the stage's own handoff says about it.
type outcome int

const (
	outcomeSucceeded outcome = iota
	outcomeFailed
	outcomeLimitReached
	// outcomeRefused: the agent ended its turn normally but its handoff
	// records that the stage did not do its work (#241). Distinct from
	// outcomeFailed, which is the machinery breaking — a crash, a provider
	// error, a failed push — not the agent's own verdict.
	outcomeRefused
)

func (o outcome) String() string {
	switch o {
	case outcomeSucceeded:
		return "succeeded"
	case outcomeLimitReached:
		return "limitReached"
	case outcomeRefused:
		return "refused"
	default:
		return "failed"
	}
}

// exitCode maps outcome to the harness exit-code contract: 0 succeeded,
// 1 failed, 2 limit reached with handoff committed, 3 refused by the
// stage's own handoff. Any non-zero code stops a workflow.
func (o outcome) exitCode() int {
	switch o {
	case outcomeSucceeded:
		return 0
	case outcomeLimitReached:
		return 2
	case outcomeRefused:
		return 3
	default:
		return 1
	}
}

// limitKind names which execution limit triggered outcomeLimitReached.
// The zero value limitNone means outcome is not outcomeLimitReached.
type limitKind string

const (
	limitNone     limitKind = ""
	limitMaxTurns limitKind = "maxTurns"
	limitMaxCost  limitKind = "maxCost"
)

// stopReasonMaxTurns is the ACP spec's documented stopReason for a
// runtime-native turn limit. Kept as a fallback in case a future goose
// version reports it gracefully, but empirically (live-tested against
// goose 1.36.0 + Vertex AI), this is NOT what actually happens — see
// the acp.ErrConnectionLost handling in classifyOutcome below.
const stopReasonMaxTurns = "max_turn_requests"

// handoffPromptText is sent once when an execution limit is reached
// (ADR 0011). Wording is limit-agnostic — the agent doesn't need to
// know whether it was turns or cost that triggered wind-down. It
// explicitly tells the agent to stop rather than resume the original
// task: live testing showed that without this, the agent — still
// holding the unfinished original instructions in context, and given
// a fresh native turn budget for this new prompt call — kept working
// the original task after writing the handoff instead of ending its
// turn.
const handoffPromptText = "You have reached your execution limit and must stop working on the original task now, regardless of what remains incomplete. Do only this: write a handoff to `.konveyor/handoff.md` documenting what you completed and what remains, then commit both your current work and `.konveyor/handoff.md` together in a single commit. Once that commit succeeds, end your turn immediately — do not resume the original task or perform any further actions."

// cancelHandoffPromptText is sent once when an attached viewer cancels
// the run (#383). The cancel stops the turn mid-step, and the harness
// only pushes commits the agent made, so without this any uncommitted
// edits are lost. Same instructions as handoffPromptText, but it says
// who stopped the run so the agent does not report a limit it never hit.
const cancelHandoffPromptText = "A person watching this run has stopped it, so you must stop working on the original task now, regardless of what remains incomplete. Do only this: write a handoff to `.konveyor/handoff.md` documenting what you completed and what remains, then commit both your current work and `.konveyor/handoff.md` together in a single commit. Once that commit succeeds, end your turn immediately — do not resume the original task or perform any further actions."

// supervisorHandoffPromptFormat is sent once when the harness's
// supervisor stopped the turn because the agent kept repeating itself
// (#383); %s is the supervisor's reason. Besides the usual handoff it
// asks what the agent was trying, so the next run does not start the
// same loop.
const supervisorHandoffPromptFormat = "The harness stopped this run because it was repeating actions without progress (%s), so you must stop working on the original task now, regardless of what remains incomplete. Do only this: write a handoff to `.konveyor/handoff.md` documenting what you completed, what remains, and what you were trying when you were stopped and why it was not working, then commit both your current work and `.konveyor/handoff.md` together in a single commit. Once that commit succeeds, end your turn immediately — do not resume the original task or perform any further actions."

// unansweredHandoffPromptText is sent once when the HITL gate stopped
// the turn because an ask_user question went unanswered (ADR 0017). The
// run still fails closed; this only keeps the work and records the open
// question, so a human can answer it on the branch and the run can resume
// (ADR 0023's record-plus-stage-boundary path). The agent must not ask
// again: with nobody answering, a second question would cancel the
// handoff too.
const unansweredHandoffPromptText = "Nobody answered your question, so this run is stopping now and you must stop working on the original task, regardless of what remains incomplete. Do not call ask_user again. Do only this: write a handoff to `.konveyor/handoff.md` documenting what you completed, what remains, and, under a heading `Open questions`, the question you asked with its options and the one you recommend, then commit both your current work and `.konveyor/handoff.md` together in a single commit. Once that commit succeeds, end your turn immediately — do not resume the original task or perform any further actions."

// checkInSteer is the supervisor's steer to a watched run with ask_user
// mounted: stop and ask the human how to go on. It is worded as a
// request to pause and check in, which the ask_user prompt guideline
// (ADR 0017 Decision 6) turns into a blocking question.
func checkInSteer(d supervisor.Decision) string {
	finding := d.Message
	if d.Kind == supervisor.Stop {
		finding = "the supervisor would stop this run: " + d.Message
	}
	return "Supervisor: " + finding + " Pause now and check in with the human before doing anything else: call " +
		"ask_user with a short status summary (what you have done, what you are trying and why it is not " +
		"working) and offer these choices: continue as you are, change approach, or stop and hand off. Do not " +
		"make any other tool call until they answer, then do what they chose."
}

// stopCause is why the primary turn ended early, when it was not a limit.
type stopCause int

const (
	stopNone stopCause = iota
	// stopViewer: an attached viewer cancelled the run.
	stopViewer
	// stopUnanswered: the HITL gate cancelled the turn on an unanswered
	// ask_user question.
	stopUnanswered
	// stopSupervisor: the harness's supervisor stopped the turn.
	stopSupervisor
)

// handoffPrompt picks the one-shot wind-down prompt a stopped turn
// gets, if any: the limit handoff (ADR 0011); the supervisor handoff,
// with supervisorReason; or, when hitlHandoff is on, the cancel handoff
// for a viewer's cancel and the unanswered-question handoff for the HITL
// gate. A turn that succeeded or failed on its own gets none.
func handoffPrompt(o outcome, cause stopCause, supervisorReason string, hitlHandoff bool) (string, bool) {
	switch {
	case o == outcomeLimitReached:
		return handoffPromptText, true
	case cause == stopSupervisor:
		return fmt.Sprintf(supervisorHandoffPromptFormat, supervisorReason), true
	case cause == stopViewer && hitlHandoff:
		return cancelHandoffPromptText, true
	case cause == stopUnanswered && hitlHandoff:
		return unansweredHandoffPromptText, true
	default:
		return "", false
	}
}

// classifyOutcome maps a SendPrompt result to a run outcome and, when
// the outcome is a limit, which limit fired. nativeMaxTurns is the
// GOOSE_MAX_TURNS value actually configured for this run (0 if maxTurns
// was unset) — see the TurnsUsed comparison below for why it's needed.
// Isolated from I/O so it's unit-testable without a live goose connection.
//
// providerError says the closing message was one of goose's provider-failure
// texts (result.ClosingProviderError()). goose renders a rejected model call
// as assistant prose and ends the turn normally, so without this a run whose
// only call was refused — a dead credential, an invalid model id — reported
// success (#231). With no turn used nothing was done, so that is a failure;
// a provider error after real work keeps whatever outcome the turn earned
// (the notice still names it) and is #129's broader contract.
func classifyOutcome(result *acp.PromptResult, err error, nativeMaxTurns int, providerError bool) (outcome, limitKind) {
	if err != nil {
		// goose does not gracefully report a stopReason when its native
		// GOOSE_MAX_TURNS limit is hit — it drops the websocket connection
		// instead (confirmed empirically; ADR 0011 assumed a graceful
		// "max_turn_requests" stopReason this goose version does not send).
		// Real turn progress plus an abrupt disconnect is the best signal
		// available that the native limit fired, rather than a genuine
		// early failure (disconnect before any turn ran).
		if errors.Is(err, acp.ErrConnectionLost) &&
			result != nil &&
			nativeMaxTurns > 0 &&
			result.TurnsUsed >= nativeMaxTurns {
			return outcomeLimitReached, limitMaxTurns
		}
		return outcomeFailed, limitNone
	}
	switch {
	case result.StopReason == "cancelled" && result.CostLimitReached:
		return outcomeLimitReached, limitMaxCost
	case result.StopReason == "cancelled":
		// Viewer-initiated cancel, not a limit — unchanged from the
		// harness's existing behavior of treating a cancelled run as a
		// failed stage.
		return outcomeFailed, limitNone
	case providerError && result.TurnsUsed == 0:
		// The model never worked: its first and only reply was the
		// provider refusing the call. Nothing happened, so this is not a
		// success (#231).
		return outcomeFailed, limitNone
	case result.StopReason == stopReasonMaxTurns:
		return outcomeLimitReached, limitMaxTurns
	case nativeMaxTurns > 0 && result.TurnsUsed >= nativeMaxTurns:
		// Confirmed empirically: goose reports a clean "end_turn" even
		// when it silently truncated the task at its native
		// GOOSE_MAX_TURNS ceiling — stopReason does not distinguish
		// "genuinely done" from "cut off by the limit" at all. Turns
		// actually used reaching the configured ceiling is the only
		// reliable signal this goose version gives us.
		return outcomeLimitReached, limitMaxTurns
	case result.CostLimitReached:
		// Cost limit was exceeded during the turn, but goose finished
		// naturally and returned a clean stopReason before the cancel
		// landed. Keep outcomeSucceeded (exit 0) so a finished run is not
		// retroactively failed, while recording limitMaxCost so terminationData
		// reflects that the cost ceiling was hit.
		return outcomeSucceeded, limitMaxCost
	default:
		return outcomeSucceeded, limitNone
	}
}

// usage is the compact usage-stats section of the termination blob.
type usage struct {
	TurnsUsed   int     `json:"turnsUsed,omitempty"`
	ContextUsed int     `json:"contextUsed,omitempty"`
	ContextSize int     `json:"contextSize,omitempty"`
	Cost        float64 `json:"cost,omitempty"`
}

// combineUsage merges the primary prompt's result with an optional
// handoff prompt's result (nil when no handoff ran). Turns are
// additive (each call's count is local to that call); cost and
// context are "last non-zero snapshot wins" — ACP cost is
// session-cumulative (a later value already includes everything
// before it) and context occupancy is a snapshot, not cumulative, so
// neither should be summed across the two calls.
func combineUsage(primary, handoff *acp.PromptResult) usage {
	u := usage{
		TurnsUsed:   primary.TurnsUsed,
		ContextUsed: primary.ContextUsed,
		ContextSize: primary.ContextSize,
		Cost:        primary.Cost,
	}
	if handoff == nil {
		return u
	}
	u.TurnsUsed += handoff.TurnsUsed
	if handoff.Cost > u.Cost {
		u.Cost = handoff.Cost
	}
	if handoff.ContextSize > 0 {
		u.ContextUsed = handoff.ContextUsed
		u.ContextSize = handoff.ContextSize
	}
	return u
}

// providerErrorSummary reduces goose's provider-error prose to the one
// line worth showing a person: the first non-empty line of the failure
// itself (acp.ProviderErrorText), not of narration the agent streamed
// before it, cut to providerErrorSummaryLen runes. text must already be
// redacted.
func providerErrorSummary(text string) string {
	if failure := acp.ProviderErrorText(text); failure != "" {
		text = failure
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if r := []rune(line); len(r) > providerErrorSummaryLen {
			line = strings.TrimSpace(string(r[:providerErrorSummaryLen-1])) + "…"
		}
		return line
	}
	return ""
}

// promptFailureDetail says why a session/prompt call failed, in as much
// detail as exists anywhere.
//
// err's own text is the base, and for a well-behaved agent that is
// enough: RPCError.Error() already appends the error's data field, which
// is where goose puts the cause when it sends one (#170). When it sends
// none — the "-32000 Authentication required" of #323, which named
// neither the provider nor the credential nor Bedrock — the reason is not
// in the error at all. It is on goose's own stdio, where the provider's
// sentence was logged and would otherwise die with the pod, so
// gooseError supplies that line (ServeProcess.ProviderError) and it is
// summarised the same way an in-band provider refusal is.
//
// gooseError is a func because fetching the line waits briefly on a
// racing writer: nothing should pay that on a call that reported its own
// cause. It may be nil.
func promptFailureDetail(err error, red *redactor, gooseError func() string) string {
	if err == nil {
		return ""
	}
	detail := red.redact(err.Error())
	var rpcErr *acp.RPCError
	if errors.As(err, &rpcErr) && rpcErr.Detail() != "" {
		return detail
	}
	if gooseError == nil {
		return detail
	}
	if line := gooseError(); line != "" {
		detail += " — " + providerErrorSummary(red.redact(line))
	}
	return detail
}

// providerErrorSummaryLen bounds the summary without cutting away the
// reason: goose renders an AWS SDK error with Debug formatting, and #231's
// Bedrock line ran ~500 runes with "The security token included in the
// request is invalid." past rune 160. At this length the termination log
// still sits well under the kubelet's 4096 bytes; writeTerminationLog's
// overflow trim remains the backstop.
const providerErrorSummaryLen = 1000

// terminationBlob is the compact JSON written to /dev/termination-log
// (ADR 0011). Kept small: the kubelet truncates termination messages
// at 4096 bytes.
type terminationBlob struct {
	ExitCode     int    `json:"exitCode"`
	Outcome      string `json:"outcome"`
	LimitReached string `json:"limitReached,omitempty"`
	// HandoffStatus is the status word the stage's handoff section
	// recorded, whatever it was, when the stage wrote one (#241). The
	// outcome says whether the harness acted on it.
	HandoffStatus string `json:"handoffStatus,omitempty"`
	StopReason    string `json:"stopReason,omitempty"`
	// MavenProxyWarning records skipped automatic proxy conversion even when
	// setup fails before the console connection is available.
	MavenProxyWarning string `json:"mavenProxyWarning,omitempty"`
	Usage             *usage `json:"usage,omitempty"`
	// Verification is what the harness itself measured: the commands from
	// the plan's `## Verification` section, re-run on the tree about to be
	// pushed, with their real exit codes (#300). HandoffStatus above is
	// the agent's account of the same work; this is the measurement, and
	// the two disagreeing is the case the field exists for.
	Verification *verification `json:"verification,omitempty"`
}

// executeErrorTerminationBlob builds the termination-log blob for an error
// returned directly by rootCmd.Execute() — a failure outside runStage's own
// deferred writeTerminationLog (e.g. a cobra flag-parsing error, so RunE
// never ran). StopReason carries this failure diagnostic, so the go error
// text goes there rather than being written as a
// raw, potentially invalid-JSON string (issue #189).
func executeErrorTerminationBlob(err error, exitCode int) terminationBlob {
	return terminationBlob{
		ExitCode:   exitCode,
		Outcome:    outcomeFailed.String(),
		StopReason: err.Error(),
	}
}

// maxTerminationLogBytes is the kubelet's hard termination-message ceiling
// (ADR 0011). Exceeding this causes the kubelet to truncate mid-JSON, breaking
// unmarshaling in the controller.
const maxTerminationLogBytes = 4096

// terminationLogSizeWarning is a safety margin below the kubelet's
// 4096-byte termination-message ceiling (ADR 0011) — a canary for a
// future field addition that grows the blob.
const terminationLogSizeWarning = 3500

// defaultTerminationLogPath is where the kubelet reads a container's
// termination message from (part of the harness contract, ADR 0011).
const defaultTerminationLogPath = "/dev/termination-log"

// terminationLogPath returns the path to write the termination blob
// to. HARNESS_TERMINATION_LOG_PATH overrides it for tests and for
// running the harness outside a Sandbox pod.
func terminationLogPath() string {
	if v := os.Getenv("HARNESS_TERMINATION_LOG_PATH"); v != "" {
		return v
	}
	return defaultTerminationLogPath
}

// writeTerminationLog marshals term and writes it to path, guaranteeing valid
// JSON within the kubelet's 4096-byte ceiling. Failure is logged, never fatal —
// it must never mask the real exit code.
func writeTerminationLog(path string, term terminationBlob) {
	data, err := json.Marshal(term)
	if err != nil {
		logging.Warn("termination log: marshal: %v", err)
		return
	}
	if len(data) > maxTerminationLogBytes {
		logging.Warn("termination log: %d bytes exceeds %d-byte limit; trimming to fit", len(data), maxTerminationLogBytes)
		// Shed payload before verdicts, biggest first: a dropped output
		// excerpt still leaves the exit code that failed the command (and
		// the full output is in the pod log either way), where a dropped
		// verification section would read as "nothing was checked".
		term.Verification = term.Verification.withoutOutput()
		if len(term.StopReason) > 200 {
			term.StopReason = truncateRuneSafe(term.StopReason, 200) + "…"
		}
		data, err = json.Marshal(term)
		if err != nil || len(data) > maxTerminationLogBytes {
			// Fall back to minimal valid JSON preserving exitCode, outcome,
			// limitReached — and the verification verdict, which is the one
			// field whose absence is read as a pass (#300). Retain the Maven
			// setup warning too, since it explains missing proxy configuration.
			term = terminationBlob{
				ExitCode:          term.ExitCode,
				Outcome:           term.Outcome,
				LimitReached:      term.LimitReached,
				Verification:      term.Verification.verdictOnly(),
				MavenProxyWarning: truncateRuneSafe(term.MavenProxyWarning, 200),
			}
			data, err = json.Marshal(term)
			if err != nil || len(data) > maxTerminationLogBytes {
				term.Verification = nil
				data, _ = json.Marshal(term)
			}
		}
	} else if len(data) > terminationLogSizeWarning {
		logging.Warn("termination log: %d bytes, approaching the kubelet's 4096-byte limit", len(data))
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		logging.Warn("termination log: write %s: %v", path, err)
	}
}

// truncateRuneSafe bounds s to maxBytes bytes without splitting a multi-byte
// UTF-8 rune, so a trimmed StopReason (which may hold arbitrary go error
// text, e.g. from executeErrorTerminationBlob) stays valid UTF-8.
func truncateRuneSafe(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
