package config

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/konveyor/migration-harness/internal/params"
)

const (
	DefaultMaxTurns = 200

	// MaxHITLTimeoutSeconds caps HARNESS_HITL_TIMEOUT_SECONDS (10 min).
	MaxHITLTimeoutSeconds = 600

	// MinVerifyTimeoutSeconds / MaxVerifyTimeoutSeconds clamp
	// HARNESS_VERIFY_TIMEOUT_SECONDS. The floor keeps a typo from making
	// every build "time out" instantly; the ceiling (1h) keeps one hung
	// command from holding the pod to its deadline.
	MinVerifyTimeoutSeconds = 30
	MaxVerifyTimeoutSeconds = 3600

	// MinVerifyTotalTimeoutSeconds / MaxVerifyTotalTimeoutSeconds clamp
	// HARNESS_VERIFY_TOTAL_TIMEOUT_SECONDS, the budget for the whole
	// verification pass rather than one command. The per-command timeout
	// alone bounds nothing useful: a plan may name a dozen commands, and
	// a pass that spends hours after the agent's turn is one a pod
	// deadline kills before the final push. The ceiling is 4h, past any
	// sane pod lifetime; the floor is one minute.
	MinVerifyTotalTimeoutSeconds = 60
	MaxVerifyTotalTimeoutSeconds = 14400

	// Default git commit identity used when the Agent/AgentRun does not
	// configure one. Preserves the historical hardcoded author.
	DefaultGitAuthorName  = "migration-agent"
	DefaultGitAuthorEmail = "migration-agent@konveyor.io"
)

type Config struct {
	Model    string
	Provider string
	Endpoint string
	APIKey   string
	MaxTurns int

	HubBaseURL   string
	HubToken     string
	HubTokenID   string
	AppID        string
	ACPSecretKey string

	TargetBranch string

	// GitAuthorName / GitAuthorEmail are the git commit identity the
	// harness applies before the agent commits. Sourced from the
	// Agent/AgentRun gitConfig (via the controller) and defaulted to
	// DefaultGitAuthor* when unset.
	GitAuthorName  string
	GitAuthorEmail string

	// Workflow stage metadata, injected by the controller for
	// AgentWorkflowRun stages. Both empty for standalone AgentRuns.
	WorkflowStage      string
	WorkflowStageCount string

	// ACPTee: the harness fronts the pod ACP port and tees the run's
	// live stream to attached viewers (default on; HARNESS_ACP_TEE=off
	// restores goose owning the port directly).
	ACPTee bool
	// HITLTimeout: how long a permission ask waits for an attached
	// viewer before the headless fallback (HARNESS_HITL_TIMEOUT_SECONDS).
	HITLTimeout time.Duration
	// HITLSteer: attached viewers may redirect the run session —
	// `_goose/unstable/session/steer` and `session/cancel` frames naming
	// the run session are relayed onto the run connection (default on;
	// HARNESS_HITL_STEER=off makes the run stream watch-only).
	HITLSteer bool
	// HITLCancelHandoff: when an attached viewer cancels the run, or the
	// HITL gate stops it on an unanswered ask_user question, the agent
	// gets the one-shot handoff prompt (write .konveyor/handoff.md, commit
	// its work; for a question, record it as open) before the stage
	// finalizes, as on a limit (#383). The outcome does not change. A
	// second cancel during the handoff stops it. Default on;
	// HARNESS_HITL_CANCEL_HANDOFF=off finalizes straight after the stop.
	HITLCancelHandoff bool
	// GatewayTier is the run's Gateway tier (KONVEYOR_GATEWAY_TIER, e.g.
	// "efficient" or "premium"; ADR 0014). Empty when the Gateway names none.
	GatewayTier string
	// Supervisor: watch the primary prompt's tool calls for loops
	// (internal/supervisor, #383). With a viewer attached it only advises
	// them; with nobody watching it steers the agent once per pattern and
	// stops the turn (then the handoff) if it keeps going. On for the
	// efficient tier; HARNESS_SUPERVISOR=on|off overrides either way.
	Supervisor bool
	// HITLAsk: the agent gets an ask_user tool (the harness's own stdio
	// MCP server) whose questions reach attached viewers as
	// elicitation/create asks and block the turn until answered; with
	// nobody watching they fail closed (cancelled, never answered for the
	// human). Default OFF: that failure mode is only acceptable to a run
	// somebody chose to watch, so the tool is opt-in — params.json
	// execution.askUser (AgentRun/stage spec.execution.askUser), or
	// HARNESS_HITL_ASK=on for a harness run outside the controller.
	// HARNESS_HITL_ASK=off wins over both.
	HITLAsk bool

	// GitWriteCheck: before the stage runs, the harness proves the
	// resolved credential can actually push to the application's source
	// repository and fails the run early when it cannot, instead of
	// spending every turn and discovering it at the final push (#247).
	// Default on; HARNESS_GIT_WRITE_CHECK=off is for setups that
	// deliberately run against a repository they never push to.
	GitWriteCheck bool

	// HubProxy inherits Hub proxies for Git and generated Maven settings.
	// HARNESS_HUB_PROXY=off skips lookup and leaves supplied settings in control.
	HubProxy bool

	// Verify: after the agent's turn and before the final push, the
	// harness runs the commands in the `## Verification` section of
	// docs/plan.md itself and records each exit code, independently of
	// what the handoff claims about them (#300). Default on;
	// HARNESS_VERIFY=off is for runs whose plan names commands the
	// sandbox cannot afford to re-run.
	Verify bool
	// VerifyEnforce: a verification command that exits non-zero fails the
	// stage. Default OFF — recording is the whole fix, and the recorded
	// result is what surfaces on AgentRun.status (#302); a reviewer acts
	// on it. Turning it on makes the harness's own measurement, not the
	// agent's account of it, decide the stage. HARNESS_VERIFY_ENFORCE=on.
	VerifyEnforce bool
	// VerifyTimeout bounds a single verification command; 0 means the
	// harness default (HARNESS_VERIFY_TIMEOUT_SECONDS, clamped to
	// [MinVerifyTimeoutSeconds, MaxVerifyTimeoutSeconds]).
	VerifyTimeout time.Duration
	// VerifyTotalTimeout bounds the verification pass as a whole, so a
	// plan naming many slow commands cannot spend the pod's remaining
	// life between the watcher stopping and the final push. 0 means the
	// harness default (HARNESS_VERIFY_TOTAL_TIMEOUT_SECONDS, clamped to
	// [MinVerifyTotalTimeoutSeconds, MaxVerifyTotalTimeoutSeconds]).
	// Commands the budget leaves unrun are recorded as a gap, which makes
	// the verdict incomplete rather than a pass.
	VerifyTotalTimeout time.Duration

	// Prompt context layers, composed by internal/prompt.
	AgentPrompt       string
	WorkflowGuide     string
	StageInstructions string

	// Params is the parsed /run/konveyor/params.json (ADR 0009): workflow
	// and agent parameter values, plus resolved execution controls. Its
	// MaxTurns, when present, overrides the default above.
	Params params.File

	// CostLimit is params.ReserveFraction of the parsed
	// execution.maxCost, in USD; 0 when maxCost is unset. SendPrompt
	// cancels the primary prompt when cumulative usage_update cost
	// reaches this threshold (ADR 0011).
	CostLimit float64
	// MaxCost is the unreserved execution.maxCost ceiling, in USD; 0
	// when unset. ACP cost is cumulative for the whole session, so the
	// handoff prompt is allowed to spend up to this full budget rather
	// than CostLimit's reserved fraction — otherwise cumulative spend
	// already sits at ~85% of MaxCost when the primary prompt stops,
	// leaving the handoff no room to run (ADR 0011).
	MaxCost float64
}

// envWithFallback reads primary first, falling back to fallback.
// This supports the transition from KONVEYOR_MODEL_PRIMARY_* to
// KONVEYOR_LLM_* env var names. Drop the fallback once all deployed
// controllers use the new names.
func envWithFallback(primary, fallback string) string {
	if v := os.Getenv(primary); v != "" {
		return v
	}
	return os.Getenv(fallback)
}

// gitAuthorFromEnv reads the commit identity as one indivisible pair: both
// KONVEYOR_GIT_AUTHOR_NAME and KONVEYOR_GIT_AUTHOR_EMAIL must be present to
// take effect, otherwise the historical default identity is used for both.
// Defaulting the two independently would let a half-set environment (e.g. a
// single user-injected variable) mix a supplied name with the default email,
// producing a hybrid author the CRD validation never sanctioned.
func gitAuthorFromEnv() (name, email string) {
	name = os.Getenv("KONVEYOR_GIT_AUTHOR_NAME")
	email = os.Getenv("KONVEYOR_GIT_AUTHOR_EMAIL")
	if name == "" || email == "" {
		return DefaultGitAuthorName, DefaultGitAuthorEmail
	}
	return name, email
}

func LoadFromEnv() (*Config, error) {
	model := envWithFallback("KONVEYOR_LLM_MODEL", "KONVEYOR_MODEL_PRIMARY_MODEL")

	required := map[string]string{
		"KONVEYOR_LLM_MODEL":      model,
		"HUB_BASE_URL":            os.Getenv("HUB_BASE_URL"),
		"APP_ID":                  os.Getenv("APP_ID"),
		"KONVEYOR_ACP_SECRET_KEY": os.Getenv("KONVEYOR_ACP_SECRET_KEY"),
		"TARGET_BRANCH":           os.Getenv("TARGET_BRANCH"),
	}
	for k, v := range required {
		if v == "" {
			return nil, fmt.Errorf("required env var %s is not set", k)
		}
	}

	gitAuthorName, gitAuthorEmail := gitAuthorFromEnv()

	cfg := &Config{
		Model:        model,
		Provider:     envWithFallback("KONVEYOR_LLM_PROVIDER", "KONVEYOR_MODEL_PRIMARY_PROVIDER"),
		Endpoint:     envWithFallback("KONVEYOR_LLM_ENDPOINT", "KONVEYOR_MODEL_PRIMARY_ENDPOINT"),
		APIKey:       envWithFallback("KONVEYOR_LLM_API_KEY", "KONVEYOR_MODEL_PRIMARY_API_KEY"),
		MaxTurns:     DefaultMaxTurns,
		HubBaseURL:   required["HUB_BASE_URL"],
		HubToken:     os.Getenv("HUB_TOKEN"),
		HubTokenID:   os.Getenv("HUB_TOKEN_ID"),
		AppID:        required["APP_ID"],
		ACPSecretKey: required["KONVEYOR_ACP_SECRET_KEY"],
		TargetBranch: required["TARGET_BRANCH"],

		GitAuthorName:  gitAuthorName,
		GitAuthorEmail: gitAuthorEmail,

		WorkflowStage:      os.Getenv("KONVEYOR_WORKFLOW_STAGE"),
		WorkflowStageCount: os.Getenv("KONVEYOR_WORKFLOW_STAGE_COUNT"),

		AgentPrompt:       os.Getenv("KONVEYOR_PROMPT"),
		WorkflowGuide:     workflowGuideFromEnv(),
		StageInstructions: os.Getenv("KONVEYOR_INSTRUCTIONS"),
	}

	paramsFile, err := params.Load(paramsFilePath())
	if err != nil {
		return nil, fmt.Errorf("load params: %w", err)
	}
	cfg.Params = paramsFile
	if n, ok := paramsFile.MaxTurns(); ok {
		cfg.MaxTurns = n
	}

	if paramsFile.Execution.MaxCost != "" {
		parsed, err := strconv.ParseFloat(paramsFile.Execution.MaxCost, 64)
		if err != nil {
			return nil, fmt.Errorf("execution.maxCost %q is not numeric: %w", paramsFile.Execution.MaxCost, err)
		}
		if math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 {
			return nil, fmt.Errorf("execution.maxCost %q must be a finite non-negative number", paramsFile.Execution.MaxCost)
		}
		if parsed > 0 {
			cfg.MaxCost = parsed
			cfg.CostLimit = parsed * params.ReserveFraction
		}
	}

	// Default-ON kill switches: the one E2E path must exercise the tee
	// (and steering), so only an explicit opt-out disables them.
	cfg.ACPTee = !envSwitchedOff("HARNESS_ACP_TEE")
	cfg.HITLSteer = !envSwitchedOff("HARNESS_HITL_STEER")
	cfg.HITLCancelHandoff = !envSwitchedOff("HARNESS_HITL_CANCEL_HANDOFF")
	cfg.GatewayTier = strings.TrimSpace(os.Getenv("KONVEYOR_GATEWAY_TIER"))
	cfg.Supervisor = (strings.EqualFold(cfg.GatewayTier, "efficient") || envSwitchedOn("HARNESS_SUPERVISOR")) &&
		!envSwitchedOff("HARNESS_SUPERVISOR")
	// ask_user is the exception: it is the one HITL feature that can FAIL
	// a run (an unanswered question, ADR 0017), so it is opt-in.
	cfg.HITLAsk = (cfg.Params.Execution.AskUser || envSwitchedOn("HARNESS_HITL_ASK")) &&
		!envSwitchedOff("HARNESS_HITL_ASK")
	cfg.GitWriteCheck = !envSwitchedOff("HARNESS_GIT_WRITE_CHECK")
	cfg.HubProxy = !envSwitchedOff("HARNESS_HUB_PROXY")
	// Verification is default-ON for the same reason the push pre-flight
	// is: the cost of running it is one build, and the cost of not
	// running it is a green run on a tree that does not compile (#300).
	// Enforcement is separately OFF, because deciding the stage on it is
	// a change in what an exit code means, not just a new measurement.
	cfg.Verify = !envSwitchedOff("HARNESS_VERIFY")
	cfg.VerifyEnforce = envSwitchedOn("HARNESS_VERIFY_ENFORCE")
	if n, err := strconv.Atoi(os.Getenv("HARNESS_VERIFY_TIMEOUT_SECONDS")); err == nil && n > 0 {
		cfg.VerifyTimeout = time.Duration(min(max(n, MinVerifyTimeoutSeconds), MaxVerifyTimeoutSeconds)) * time.Second
	}
	if n, err := strconv.Atoi(os.Getenv("HARNESS_VERIFY_TOTAL_TIMEOUT_SECONDS")); err == nil && n > 0 {
		cfg.VerifyTotalTimeout = time.Duration(min(max(n, MinVerifyTotalTimeoutSeconds), MaxVerifyTotalTimeoutSeconds)) * time.Second
	}
	if n, err := strconv.Atoi(os.Getenv("HARNESS_HITL_TIMEOUT_SECONDS")); err == nil && n > 0 {
		// Ceiling: a single ask parking the run for hours isn't HITL,
		// it's abandonment — the pod deadline should not be spent inside
		// one unanswered dialog.
		if n > MaxHITLTimeoutSeconds {
			n = MaxHITLTimeoutSeconds
		}
		cfg.HITLTimeout = time.Duration(n) * time.Second
	}

	return cfg, nil
}

// envSwitchedOff reports whether a default-ON feature env var is set to an
// explicit opt-out value.
func envSwitchedOff(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "off", "false", "0", "disabled":
		return true
	}
	return false
}

func envSwitchedOn(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "on", "true", "1", "enabled":
		return true
	}
	return false
}

// paramsFilePath returns the path to the controller-written params.json
// (ADR 0009). HARNESS_PARAMS_FILE overrides the contract path, for tests
// and for running the harness outside a Sandbox pod (see hack/harness-*).
func paramsFilePath() string {
	if v := os.Getenv("HARNESS_PARAMS_FILE"); v != "" {
		return v
	}
	return params.Path
}

// workflowGuideFromEnv reads the workflow guide the controller injects.
//
// The canonical env var is KONVEYOR_WORKFLOW_GUIDE (set by the controller).
// KONVEYOR_PLAYBOOK_INSTRUCTIONS is the legacy name; drop the fallback
// once all deployed controllers use the new name.
func workflowGuideFromEnv() string {
	if v := os.Getenv("KONVEYOR_WORKFLOW_GUIDE"); v != "" {
		return v
	}
	return os.Getenv("KONVEYOR_PLAYBOOK_INSTRUCTIONS")
}
