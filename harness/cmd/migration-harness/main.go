package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/konveyor/agentic-controller/api/skill"
	"github.com/konveyor/migration-harness/internal/acp"
	"github.com/konveyor/migration-harness/internal/askuser"
	"github.com/konveyor/migration-harness/internal/config"
	"github.com/konveyor/migration-harness/internal/git"
	"github.com/konveyor/migration-harness/internal/goose"
	"github.com/konveyor/migration-harness/internal/hub"
	"github.com/konveyor/migration-harness/internal/logging"
	"github.com/konveyor/migration-harness/internal/params"
	"github.com/konveyor/migration-harness/internal/prompt"
	"github.com/konveyor/migration-harness/internal/proxy"
	"github.com/konveyor/migration-harness/internal/supervisor"
	"github.com/konveyor/migration-harness/internal/tee"
	"github.com/konveyor/migration-harness/internal/watcher"
)

var rootCmd = &cobra.Command{
	Use:   "migration-harness",
	Short: "Thin git plumbing wrapper for goose-based migration stages",
}

// exitCode carries runStage's exit code out of cobra's RunE closure —
// cobra's own Execute() error handling only distinguishes "no error"
// from "error", which cannot express the harness's exit-code contract
// (ADR 0011/0018: 0 succeeded, 1 failed, 2 limit reached, 3 refused).
var exitCode int

// ranRunStage records whether runCmd's RunE actually ran. runStage's own
// deferred writeTerminationLog already records the stage outcome (with usage
// stats and the real ACP stop reason) whenever it does — main's generic
// post-Execute error handling must not write a second, sparser blob on top
// of it (issue #189).
var ranRunStage bool

var runCmd = &cobra.Command{
	Use:   "run",
	Short: "Run a single migration stage (plan, execute, or verify)",
	RunE: func(cmd *cobra.Command, args []string) error {
		ranRunStage = true
		code, err := runStage(cmd, args)
		exitCode = code
		return err
	},
}

// askUserCmd is the stdio MCP server goose spawns for the ask_user tool
// (listed in session/new mcpServers by runStage). It never loads the
// harness config — it only speaks MCP on stdin/stdout.
var askUserCmd = &cobra.Command{
	Use:    askuser.Subcommand,
	Short:  "Serve the ask_user MCP tool over stdio (started by goose, not by hand)",
	Hidden: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		srv := askuser.New(os.Stdout, func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, format+"\n", args...)
		})
		err := srv.Serve(ctx, os.Stdin)
		if err == context.Canceled {
			return nil
		}
		return err
	},
}

func init() {
	rootCmd.AddCommand(runCmd)
	rootCmd.AddCommand(askUserCmd)
}

func main() {
	if err := rootCmd.Execute(); err != nil {
		if exitCode == 0 {
			// Safety net: an error surfaced from outside runStage (e.g. a
			// cobra flag-parsing error, so RunE never ran) leaves exitCode
			// at its zero value — that must still mean failure.
			exitCode = 1
		}
		if !ranRunStage {
			// Surface the failure message on the pod termination log so the
			// reason reaches the AgentRun's Ready condition, not solely the
			// logs (#143). Only needed when runStage's own deferred
			// writeTerminationLog never ran — e.g. a cobra flag-parsing
			// error.
			writeTerminationLog(terminationLogPath(), executeErrorTerminationBlob(err, exitCode))
		}
		os.Exit(exitCode)
	}
	os.Exit(exitCode)
}

func runStage(cmd *cobra.Command, args []string) (code int, err error) {
	red := newRedactor()
	var mavenProxyWarning string
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Written on the way out regardless of how runStage returns — early
	// setup failures keep this safe default; a real prompt outcome
	// overwrites it below (ADR 0011: the blob is written "on exit").
	term := terminationBlob{ExitCode: 1, Outcome: outcomeFailed.String()}
	defer func() {
		// A setup failure (config, hub resolution, clone, ...) returns
		// before term ever gets a StopReason — back it with the actual
		// returned error so the diagnostic isn't lost, without clobbering a
		// more specific reason (e.g. the ACP stop reason from a completed
		// turn) that a later stage already recorded.
		if err != nil && term.StopReason == "" {
			term.StopReason = err.Error()
		}
		term.StopReason = red.redact(term.StopReason)
		term.MavenProxyWarning = red.redact(mavenProxyWarning)
		if err != nil {
			if safe := red.redact(err.Error()); safe != err.Error() {
				err = errors.New(safe)
			}
		}
		writeTerminationLog(terminationLogPath(), term)
	}()

	// 1. Load config from env
	cfg, err := config.LoadFromEnv()
	if err != nil {
		return 1, fmt.Errorf("config: %w", err)
	}

	// 2. Resolve app info + git creds from Hub
	cloneDir := os.Getenv("HARNESS_WORK_DIR")
	if cloneDir == "" {
		cloneDir = "/workspace/repo"
	}

	// Fail-closed token revocation: always register cleanup when a valid
	// token ID exists. The defer decides at exit time whether to actually
	// revoke — only an intermediate workflow stage that succeeded skips
	// revocation (the next stage needs the token). Every other exit path
	// (failure, last stage, standalone run) revokes immediately.
	hubClient := hub.NewClient(cfg.HubBaseURL, cfg.HubToken)
	var stageSucceeded bool
	if tokenID, ok := parseHubTokenID(cfg); ok {
		intermediate := isIntermediateWorkflowStage(cfg)
		defer func() {
			if intermediate && stageSucceeded {
				logging.Info("intermediate workflow stage succeeded — deferring token revocation to next stage")
				return
			}
			if intermediate {
				logging.Warn("intermediate workflow stage failed — revoking token early (no subsequent stage will run)")
			}
			if err := hubClient.RevokeToken(tokenID); err != nil {
				logging.Warn("hub token revocation (id=%d): %v", tokenID, err)
			} else {
				logging.Ok("hub token revoked (id=%d)", tokenID)
			}
		}()
	} else if cfg.HubTokenID == "" && cfg.HubToken != "" {
		logging.Warn("HUB_TOKEN_ID not set — skipping token revocation (token will expire via TTL)")
	} else if cfg.HubTokenID != "" {
		logging.Warn("HUB_TOKEN_ID %q is not a valid numeric ID — skipping token revocation", cfg.HubTokenID)
	}

	creds, err := resolveFromHub(cfg, hubClient)
	if err != nil {
		return 1, fmt.Errorf("hub resolution: %w", err)
	}
	// Model text is logged at stage end; whatever it says, the
	// credentials goose can read must not be in it. Maven setup adds the
	// secrets from the effective settings file before goose starts.
	red = newRedactor(cfg.APIKey, cfg.HubToken, cfg.ACPSecretKey, creds.Token)
	if creds.PrivateKey != "" {
		red.addSecrets(creds.KeyPassphrase)
		red.addSecrets(privateKeyFragments(creds.PrivateKey)...)
	}

	if cfg.TargetBranch == creds.Branch {
		return 1, fmt.Errorf("TARGET_BRANCH %q must differ from source branch", cfg.TargetBranch)
	}
	creds.Branch = cfg.TargetBranch

	var inherited []proxy.Config
	if cfg.HubProxy {
		inherited, err = hubClient.FetchProxies()
		if err != nil {
			return 1, fmt.Errorf("Hub proxy resolution: %w; set HARNESS_HUB_PROXY=off to use supplied proxy settings", err)
		}
	}
	proxyPolicy, err := proxy.New(inherited, os.LookupEnv)
	if err != nil {
		return 1, fmt.Errorf("Hub proxy configuration: %w; set HARNESS_HUB_PROXY=off to use supplied proxy settings", err)
	}
	red.addSecrets(proxyPolicy.Secrets()...)
	restoreGitProxy := git.ConfigureProxy(proxyPolicy.GitProxy)
	defer restoreGitProxy()
	// Bounds the dial and handshake of every SSH connection go-git
	// opens — clone, pushes, watcher pushes — without capping the
	// transfers themselves.
	restoreSSHHandshakeBudget := git.LimitSSHHandshake()
	defer restoreSSHHandshakeBudget()

	mavenProxyWarning, err = prepareMavenSettings(hubClient, cfg.AppID, red, proxyPolicy.HubProxies()...)
	if err != nil {
		return 1, fmt.Errorf("Maven settings: %w", err)
	}

	// 3. Clone, strip creds, checkout branch
	logging.Header("Git Setup")
	logging.Info("cloning %s...", creds.RepoURL)

	repo, err := git.Clone(ctx, creds, cloneDir)
	if err != nil {
		return 1, fmt.Errorf("clone: %w", err)
	}

	if err := git.ConfigureAuthor(repo, cfg.GitAuthorName, cfg.GitAuthorEmail); err != nil {
		return 1, fmt.Errorf("configure git author: %w", err)
	}

	if err := git.StripCredentials(repo); err != nil {
		return 1, fmt.Errorf("strip credentials: %w", err)
	}
	hub.ClearEnv()

	if err := git.CheckoutBranch(repo, creds.Branch); err != nil {
		return 1, fmt.Errorf("checkout branch %s: %w", creds.Branch, err)
	}
	logging.Ok("cloned to %s, branch %s", cloneDir, creds.Branch)

	// Base of this stage run: everything past this commit is work the run
	// produced. Taken after the checkout, so it is the tip of the branch
	// that will be pushed. Push compares the branch against it so runs
	// that produce no commits do not create empty remote branches, and
	// the closing rung counts from it.
	baseSHA, err := git.HeadSHA(repo)
	if err != nil {
		// Fail open — an unknown base must never block a push of real work.
		logging.Warn("resolve base commit: %v", err)
	}

	// 3b. Pre-flight the push. The clone above only proves the repository
	// can be read, which a public repository grants anonymously; the
	// first thing needing write access is the final push, by which point
	// every turn and every dollar of the run is already spent (#247). One
	// remote round trip here buys the whole run.
	if cfg.GitWriteCheck {
		switch err := git.CheckWriteAccess(ctx, creds); {
		case errors.Is(err, git.ErrNoWriteAccess):
			// The go-git error names what the server said; the returned
			// error names what the viewer can do about it.
			logging.Err("git write access pre-flight: %s", red.redact(err.Error()))
			return 1, gitWriteAccessError(creds)
		case err != nil:
			// Inconclusive, not a refusal. The clone just succeeded, so
			// killing the run over a round trip that proved nothing would
			// cost more than the late push failure it guards against.
			logging.Warn("git write access pre-flight inconclusive: %s — continuing",
				red.redact(err.Error()))
		default:
			logging.Ok("push access confirmed for %s", creds.RepoURL)
		}
	} else {
		logging.Warn("push pre-flight disabled (HARNESS_GIT_WRITE_CHECK=off) — a missing or " +
			"read-only credential will not surface until the final push")
	}

	// 4. Discover skills early — controls which setup steps run
	skillPaths, err := discoverSkills()
	if err != nil {
		return 1, fmt.Errorf("discover skills: %w", err)
	}
	hasSkills := len(skillPaths) > 0

	// Always-loaded rules. The runtime discovers on-demand skills itself and
	// the agent reads them when it judges them relevant, but nothing
	// guarantees it ever reads a rule, so the harness puts those in the prompt
	// (ADR 0014). The loader decided which are rules and recorded them, since
	// a skill's directory is its frontmatter name and nothing outside the
	// image knows that (ADR 0015).
	manifest, err := skill.ReadManifest(skillsDir())
	if err != nil {
		return 1, fmt.Errorf("read skill manifest: %w", err)
	}
	rules, err := skill.RuleContent(skillsDir(), manifest)
	if err != nil {
		return 1, fmt.Errorf("read rules: %w", err)
	}
	if len(rules) > 0 {
		names := make([]string, 0, len(rules))
		for _, r := range rules {
			names = append(names, r.Name)
		}
		logging.Info("always-loaded rules: %s", strings.Join(names, ", "))
	}

	// Grounding data the first plan rung reports: -1 until the analysis
	// was actually fetched (skills are what consume it).
	insightCount := -1
	if hasSkills {
		home, err := os.UserHomeDir()
		if err != nil {
			return 1, fmt.Errorf("resolve home dir: %w", err)
		}
		if err := symlinkSkillsDir(home, skillsDir()); err != nil {
			return 1, fmt.Errorf("skill symlink: %w", err)
		}
		logging.Ok("symlinked %s/.agents/skills → %s", home, skillsDir())

		// 4b. Write analysis to workspace (if resolved from Hub). Uncommitted:
		// the entry point never commits files itself; all commits are authored
		// by the agent.
		if n, err := fetchAndWriteAnalysis(hubClient, cfg.AppID, cloneDir); err != nil {
			logging.Warn("analysis fetch: %v", err)
		} else {
			insightCount = n
		}
	}

	// 5. Start goose serve. With the ACP tee (default) goose binds
	// loopback on :4001 and the harness owns the pod's :4000 endpoint;
	// with HARNESS_ACP_TEE=off goose takes :4000 itself as before.
	logging.Header("Goose Setup")
	goosePort := 0
	if cfg.ACPTee {
		goosePort = goose.LoopbackACPPort
	}
	srv, err := goose.StartServe(ctx, goose.ServeConfig{
		Port:         goosePort,
		BindLoopback: cfg.ACPTee,
		SecretKey:    cfg.ACPSecretKey,
		Provider:     cfg.Provider,
		Model:        cfg.Model,
		APIKey:       cfg.APIKey,
		Endpoint:     cfg.Endpoint,
		Mode:         cfg.Params.Execution.Mode,
		MaxTurns:     cfg.MaxTurns,
	})
	if err != nil {
		return 1, fmt.Errorf("start goose serve: %w", err)
	}
	defer srv.Stop()

	// 6. Connect ACP, create session
	wsClient, err := acp.WaitReadyDial(ctx, "127.0.0.1", srv.Port(), srv.SecretKey(), 30*time.Second)
	if err != nil {
		return 1, fmt.Errorf("connect to goose: %w", err)
	}
	defer wsClient.Close()

	session := acp.NewSessionClient(wsClient)
	// ask_user: the harness binary doubles as a stdio MCP server giving the
	// agent one tool whose questions reach attached viewers (through the
	// tee) and block the turn until answered — the in-turn "stop and
	// confirm" the transcript otherwise cannot express.
	var mcpServers []acp.MCPServer
	if cfg.HITLAsk {
		if self, err := os.Executable(); err == nil {
			mcpServers = append(mcpServers, acp.MCPServer{
				Name:    askuser.ToolName,
				Command: self,
				Args:    []string{askuser.Subcommand},
				Env:     []acp.EnvVar{},
			})
		} else {
			logging.Warn("ask_user tool disabled: cannot resolve harness executable: %v", err)
		}
	}
	sessionID, err := session.CreateSession(ctx, cloneDir, mcpServers)
	if err != nil {
		return 1, fmt.Errorf("create session: %w", err)
	}
	if len(mcpServers) > 0 {
		logging.Ok("ask_user tool mounted (questions reach attached viewers; an unanswered one fails the run)")
	} else if !cfg.HITLAsk {
		logging.Info("ask_user tool not mounted (opt in with spec.execution.askUser or HARNESS_HITL_ASK=on)")
	}

	// 6b. Expose the run: tee listener on the pod ACP port. Viewers get
	// a verbatim pipe to goose plus the run session's live stream —
	// message/thought chunks, tool calls, usage — and may redirect the
	// run (steer/cancel) unless HARNESS_HITL_STEER=off. Permission asks
	// are offered to whoever is watching. Failure here never fails the
	// run — it only loses live viewers.
	var teeSrv *tee.Server
	if cfg.ACPTee {
		t := tee.New(tee.Config{
			SecretKey:    cfg.ACPSecretKey,
			UpstreamAddr: fmt.Sprintf("127.0.0.1:%d", srv.Port()),
			HITLTimeout:  cfg.HITLTimeout,
			SteerEnabled: cfg.HITLSteer,
		})
		if err := t.Start(goose.DefaultACPPort); err != nil {
			logging.Warn("ACP tee: %v — run continues without live viewers", err)
		} else {
			defer t.Stop()
			t.AttachRun(wsClient, sessionID)
			session.SetPermissionForwarder(t)
			teeSrv = t
			logging.Ok("ACP tee on :%d (goose loopback :%d, viewer steering %s)",
				goose.DefaultACPPort, srv.Port(), map[bool]string{true: "on", false: "off"}[cfg.HITLSteer])
		}
	}

	// Harness lifecycle → viewer status frames, in standard ACP
	// vocabulary. Everything is a no-op without a live tee.
	prepRung := planPrepRung(creds.RepoURL, creds.Branch, insightCount, red)
	prepMeta := planPrepMeta(creds.RepoURL, creds.Branch, insightCount, red)
	// turnsSeen is the run's turn count so far across the primary prompt
	// and the handoff; the task rung re-renders with it on every turn.
	var turnsSeen atomic.Int64
	// pushesLanded counts the pushes that actually moved the remote
	// branch, and commitsPushed the commits they carried — the two
	// numbers the bottom rung reports. Pushes that reached the remote
	// and found nothing new are not counted: the watcher fires on file
	// activity rather than on commits, so most of its pushes are
	// already-up-to-date and counting those would report tens of
	// "pushes" for one commit. commitsPushed stays -1 ("not counted yet")
	// until the final push: counting it walks git history, which has no
	// business running on the per-turn ladder path.
	var pushesLanded, commitsPushed atomic.Int64
	commitsPushed.Store(-1)
	emitPlan := func(prep, agentRun, finish string) {
		if teeSrv == nil {
			return
		}
		// Read each counter once and hand the same value to both
		// renderings of its rung: re-reading for the sentence and again
		// for the fields would let a turn land between the two and
		// publish a frame that contradicts itself.
		turns := int(turnsSeen.Load())
		pushes, commits := int(pushesLanded.Load()), int(commitsPushed.Load())
		teeSrv.EmitRunUpdate(map[string]any{
			"sessionUpdate": "plan",
			"entries": []map[string]any{
				planEntry(prepRung, prep, prepMeta),
				planEntry(planTaskRung(cfg, red, turns), agentRun, planTaskMeta(cfg, red, turns)),
				planEntry(planPushRung(creds.Branch, pushes, commits, finish == "completed"), finish, planPushMeta(creds.Branch, pushes, commits)),
			},
		})
	}
	var pushSeq atomic.Int64
	emitPush := func(title string, fn func() (git.PushOutcome, error)) (git.PushOutcome, error) {
		// Only a push that moved the remote counts towards the rung: one
		// that was skipped, failed, or found the remote already holding
		// every commit put nothing new on the branch.
		run := func() (git.PushOutcome, error) {
			outcome, err := fn()
			if err == nil && outcome == git.PushAdvanced {
				pushesLanded.Add(1)
			}
			return outcome, err
		}
		if teeSrv == nil {
			return run()
		}
		id := fmt.Sprintf("harness-push-%d", pushSeq.Add(1))
		teeSrv.EmitRunUpdate(map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": id, "title": title,
			"kind": "execute", "status": "in_progress",
		})
		outcome, err := run()
		status := "completed"
		if err != nil {
			status = "failed"
		}
		teeSrv.EmitRunUpdate(map[string]any{
			"sessionUpdate": "tool_call_update", "toolCallId": id, "status": status,
		})
		return outcome, err
	}
	emitNotice := func(format string, args ...any) {
		if teeSrv == nil {
			return
		}
		teeSrv.EmitRunNotice(fmt.Sprintf(format, args...))
	}
	// emitOutcome is emitNotice for the one line that says how the stage
	// ended — kept in the replay ring so a viewer attaching after the run
	// is told the result rather than a frozen ladder.
	emitOutcome := func(format string, args ...any) {
		if teeSrv == nil {
			return
		}
		teeSrv.EmitRunOutcome(fmt.Sprintf(format, args...))
	}

	// Workspace prep all happened before the tee existed; publish it as
	// already done so a viewer's first glance shows the ladder.
	emitPlan("completed", "pending", "pending")
	if mavenProxyWarning != "" {
		emitNotice("%s", red.redact(mavenProxyWarning))
	}

	// 7. Build prompt from context layers
	stagePrompt := prompt.Build(prompt.Layers{
		AgentPrompt:   cfg.AgentPrompt,
		Rules:         rules,
		WorkflowGuide: cfg.WorkflowGuide,
		Parameters:    params.RenderSection(cfg.Params),
		StageTask:     cfg.StageInstructions,
		AskUser:       len(mcpServers) > 0,
	})

	// 8. Start filesystem watcher BEFORE blocking prompt
	pushFn := func() error {
		_, err := emitPush(fmt.Sprintf("git push to branch %s (auto-commit watcher)", creds.Branch), func() (git.PushOutcome, error) {
			return git.Push(ctx, creds, repo, creds.Branch, baseSHA)
		})
		return err
	}
	w, err := watcher.New(cloneDir, pushFn)
	if err != nil {
		return 1, fmt.Errorf("create watcher: %w", err)
	}
	if err := w.Start(ctx); err != nil {
		return 1, fmt.Errorf("start watcher: %w", err)
	}
	defer w.Stop()

	// 9. Send the primary ACP prompt (blocks until goose finishes
	// naturally, hits its native GOOSE_MAX_TURNS, or the harness cancels
	// it for cost — ADR 0011).
	logging.Header("Running Stage")
	logging.Info("max turns: %d", cfg.MaxTurns)
	emitPlan("completed", "in_progress", "pending")
	if teeSrv != nil {
		teeSrv.SetRunActive(true)
	}
	// Turns re-emit the ladder so the task rung shows progress against
	// the budget instead of one spinner for the whole turn — but on a
	// stride, not every turn: a 200-turn run would otherwise broadcast
	// 200 ladders, each one a full-state frame fanned out to every
	// attached viewer. The handler fires from SendPrompt's own goroutine
	// between notifications; turnBase carries the primary's count into
	// the handoff prompt, whose result counts from zero again.
	//
	// turnsSeen is stored on every turn regardless, so the ladder emitted
	// after the run (step 9b below) always renders the exact final count.
	turnBase := 0
	session.SetTurnHandler(func(n int) {
		total := turnBase + n
		turnsSeen.Store(int64(total))
		if shouldEmitTurn(total, cfg.MaxTurns) {
			emitPlan("completed", "in_progress", "pending")
		}
	})
	// The supervisor (#383): on efficient-tier models, watch the primary
	// prompt's tool calls for loops. The person watching is the
	// supervisor: while a viewer is attached it leaves the decision to
	// them. With ask_user mounted it steers the agent to check in — call
	// ask_user with a status summary and choices — which parks the turn
	// until the human answers (ADR 0017 Decision 6 makes a steer asking to
	// check in and the blocking question compose); without it, it only
	// advises them (the pattern and a suggested steer, as a notice). With nobody watching — an unattended pipeline
	// run — it acts: each pattern is steered once, and if the agent keeps
	// going the turn is stopped and the handoff below commits the work.
	// It ignores the handoff prompt's own calls.
	var primaryDone atomic.Bool
	if cfg.Supervisor {
		sup := supervisor.New()
		logging.Info("supervisor on (gateway tier %q): watching tool calls for loops", cfg.GatewayTier)
		session.SetToolCallHandler(func(tc acp.ToolCall) {
			if primaryDone.Load() {
				return
			}
			d := sup.Observe(tc.Title, tc.RawInput)
			if d.Kind != supervisor.None && teeSrv != nil && teeSrv.Watched() && cfg.HITLAsk {
				logging.Warn("supervisor (%s): asking the agent to check in with the viewer — %s", d.Rule, d.Message)
				emitNotice("supervisor (%s): %s — asking the agent to check in with you", d.Rule, d.Message)
				go func() {
					if err := session.Steer(ctx, checkInSteer(d)); err != nil {
						logging.Warn("supervisor check-in steer: %s", red.redact(err.Error()))
					}
				}()
				return
			}
			if d.Kind != supervisor.None && teeSrv != nil && teeSrv.Watched() {
				switch d.Kind {
				case supervisor.Steer:
					logging.Warn("supervisor (%s): advising the viewer — %s", d.Rule, d.Message)
					emitNotice("supervisor (%s) — suggested steer: %s", d.Rule, d.Message)
				case supervisor.Stop:
					logging.Warn("supervisor (%s): advising the viewer to stop — %s", d.Rule, d.Message)
					emitNotice("supervisor (%s) — suggests stopping this run: %s. Cancel to stop it; "+
						"the agent will commit its work and write a handoff first", d.Rule, d.Message)
				}
				return
			}
			switch d.Kind {
			case supervisor.Steer:
				logging.Warn("supervisor (%s): steering — %s", d.Rule, d.Message)
				emitNotice("supervisor (%s): %s", d.Rule, d.Message)
				// Steer waits for the runtime's answer; the handler runs
				// on SendPrompt's goroutine, which must keep reading.
				go func() {
					if err := session.Steer(ctx, "Supervisor: "+d.Message); err != nil {
						logging.Warn("supervisor steer: %s", red.redact(err.Error()))
					}
				}()
			case supervisor.Stop:
				logging.Warn("supervisor (%s): stopping the turn — %s", d.Rule, d.Message)
				emitNotice("supervisor stopped the run (%s): %s", d.Rule, d.Message)
				session.StopTurn(d.Message)
			}
		})
	}
	// Sent-at is the floor on the search of goose's stdio for the reason a
	// failed call does not carry (#323): an error goose logged before this
	// prompt belongs to something else.
	promptSentAt := time.Now()
	primaryResult, err := session.SendPrompt(ctx, sessionID, []acp.ContentBlock{
		{Type: "text", Text: stagePrompt},
	}, cfg.CostLimit)
	// When the call came back, which is what a goose error line has to be
	// near to be about it. Taken before anything else runs, so the
	// measurement is of the call and not of the work below it.
	promptReturnedAt := time.Now()
	primaryDone.Store(true)
	if primaryResult != nil {
		turnBase = primaryResult.TurnsUsed
		turnsSeen.Store(int64(turnBase))
	}
	if teeSrv != nil {
		teeSrv.SetRunActive(false)
	}

	// The closing message is read first: a provider refusal rendered as
	// prose decides the outcome when no turn was used (#231).
	providerErr := primaryResult != nil && logAgentClosingMessage(primaryResult, red)
	providerRejected := providerErr && primaryResult.TurnsUsed == 0
	var providerSummary string
	if providerErr {
		providerSummary = providerErrorSummary(red.redact(primaryResult.FinalMessage()))
	}
	stageOutcome, limit := classifyOutcome(primaryResult, err, params.NativeTurnLimit(cfg.MaxTurns), providerErr)

	// An unanswered ask_user question is a HITL gate the harness stopped the
	// turn on: it also surfaces as stopReason=cancelled (the harness fired
	// session/cancel), so check it before the viewer-cancel case and give it
	// its own message rather than blaming a viewer.
	hitlUnanswered := session.HITLGateUnanswered()
	// The supervisor's stop also surfaces as stopReason=cancelled; it is
	// the harness's own decision, not a viewer's.
	supervisorStop := session.StoppedBy()
	viewerCancelled := err == nil && primaryResult != nil &&
		primaryResult.StopReason == "cancelled" && !primaryResult.CostLimitReached && !hitlUnanswered &&
		supervisorStop == ""
	switch {
	case hitlUnanswered:
		logging.Err("run stopped: an ask_user question went unanswered (HITL gate, fail-closed)")
	case supervisorStop != "":
		logging.Warn("run stopped by the supervisor: %s", supervisorStop)
	case viewerCancelled:
		logging.Warn("run cancelled by an attached viewer")
	}
	// What the failure was, with the provider's own sentence recovered
	// from goose's stdio when the ACP error did not carry one (#323).
	// Built once: it is what the log, the viewer, the termination blob
	// and the returned error all say.
	promptDetail := promptFailureDetail(err, red, func() string {
		return srv.ProviderError(promptSentAt, promptReturnedAt, goose.ProviderErrorGrace)
	})
	if err != nil {
		logging.Err("prompt failed: %s", promptDetail)
	}
	// Tell the people watching in words they can act on: the console
	// viewer has no pod log, but the provider's own error names the fix.
	switch {
	case providerRejected:
		emitNotice("the model provider rejected the call — no work was done: %s", providerSummary)
	case providerErr:
		emitNotice("the model provider rejected a call after %d turns: %s", primaryResult.TurnsUsed, providerSummary)
	case err != nil && stageOutcome == outcomeFailed:
		// A call that never came back has no closing message to read, so
		// without this the viewer was told "stage failed" and nothing else.
		emitNotice("the model call failed: %s", promptDetail)
	}

	// 9b. One-shot handoff prompt when a limit was reached (ADR 0011) or
	// an attached viewer cancelled the run (#383). A handoff-prompt
	// error is logged only — the outcome stands regardless; the watcher
	// has been pushing the agent's commits throughout the run, so
	// committed work isn't lost even if this best-effort round trip
	// fails. The tee still relays a viewer's session/cancel during the
	// handoff, so a second cancel stops it.
	var handoffResult *acp.PromptResult
	cause := stopNone
	switch {
	case hitlUnanswered:
		cause = stopUnanswered
	case supervisorStop != "":
		cause = stopSupervisor
	case viewerCancelled:
		cause = stopViewer
	}
	if handoffText, ok := handoffPrompt(stageOutcome, cause, supervisorStop, cfg.HITLCancelHandoff); ok {
		switch {
		case stageOutcome == outcomeLimitReached:
			logging.Warn("execution limit reached (%s) — sending handoff prompt", limit)
		case cause == stopSupervisor:
			logging.Warn("sending handoff prompt so the agent can commit its work before the supervisor's stop")
		case cause == stopUnanswered:
			logging.Warn("sending handoff prompt so the agent can commit its work and record the open question (the run still fails: HITL gate)")
		default:
			logging.Warn("sending handoff prompt so the agent can commit its work (cancel again to stop it; HARNESS_HITL_CANCEL_HANDOFF=off to skip)")
			emitNotice("run cancelled by viewer — asking the agent to write a handoff and commit its work; cancel again to stop it now")
		}
		// ACP cost is session-cumulative (combineUsage relies on the same
		// fact), so the handoff call must compare against the full
		// configured MaxCost, not the primary's reserved CostLimit —
		// cumulative spend already sits at ~85% of MaxCost when the
		// primary stops, so reusing CostLimit here would leave the
		// handoff no room to write .konveyor/handoff.md and commit
		// before being cancelled itself.
		var handoffErr error
		handoffResult, handoffErr = session.SendPrompt(ctx, sessionID, []acp.ContentBlock{
			{Type: "text", Text: handoffText},
		}, cfg.MaxCost)
		if handoffErr != nil {
			logging.Warn("handoff prompt: %s — continuing, the %s outcome stands", red.redact(handoffErr.Error()), stageOutcome)
		}
		if handoffResult != nil {
			logAgentClosingMessage(handoffResult, red)
		}
	}
	emitPlan("completed", "completed", "in_progress")

	// 10. Check goose health — a crash overrides any outcome above.
	if !srv.Alive() {
		logging.Err("goose serve crashed")
		stageOutcome, limit = outcomeFailed, limitNone
	}

	// 11. Check for uncommitted work
	if wt, err := repo.Worktree(); err == nil {
		if st, err := wt.Status(); err == nil && !st.IsClean() {
			logging.Warn("worktree dirty at stage end — agent left %d uncommitted paths", len(st))
		}
	}

	// 11b. The stage's own verdict (#241). The catalog skills record
	// whether the stage did its work as `- Status:` in their handoff
	// section and then end the turn normally, so the ACP result alone
	// reads a refusal as success. Only a turn that earned success is
	// re-read: a limit, crash or provider failure keeps its outcome, and
	// the limit handoff is not a verdict on finished work.
	var verdict handoffVerdict
	if stageOutcome == outcomeSucceeded {
		if v, ok := stageHandoff(cloneDir, repo, baseSHA, red); ok {
			verdict = v
			switch {
			case v.failed():
				stageOutcome = outcomeRefused
				msg := "handoff reports Status: failed — the stage did not do its work"
				if v.Detail != "" {
					msg += ": " + v.Detail
				}
				logging.Warn("%s", msg)
			case v.recognised():
				logging.Info("handoff reports Status: %s", red.redact(v.Status))
			default:
				logging.Warn("handoff reports Status: %q, which the harness does not recognise "+
					"(completed, passed, failed) — ignored", red.redact(v.Status))
			}
		}
	}

	// 12. Stop watcher before final push
	w.Stop()

	// 12b. The harness's own verdict (#300). Step 11b read what the stage
	// SAYS about its work; this measures it, by running the commands the
	// plan's own `## Verification` section names and recording their exit
	// codes. Run after the watcher stops so build artefacts do not wake it,
	// and before the push, so the record describes the tree that lands on
	// the branch.
	//
	// Only a turn that earned success is measured: a crash, a limit or a
	// refusal already says the stage did not finish, and spending a build
	// to confirm it buys nothing. Those record the reason instead, because
	// an absent verification reads as a pass.
	var verified *verification
	switch {
	case !cfg.Verify:
		verified = notRun("disabled (HARNESS_VERIFY=off)")
	case stageOutcome != outcomeSucceeded:
		verified = notRun("stage outcome %s — the harness verifies a turn that claims success", stageOutcome)
	default:
		// creds.Branch, not HEAD: the branch is what the final push sends
		// (#281), so it is the only commit a result may claim to describe.
		verified = runPlanVerification(ctx, repo, cloneDir, creds.Branch, cfg.VerifyTimeout, cfg.VerifyTotalTimeout, red)
	}
	// Measured on every stage; acted on only where the plan's verification
	// is meant to hold by now. See enforceVerification.
	enforceVerify := enforceVerification(cfg, verified)
	if verified.unmet() {
		// The console viewer has no pod log; this is the only place a
		// person watching is told the tree does not do what it claims, or
		// that part of it went unchecked.
		if verified.failed() {
			emitNotice("the harness re-ran the plan's verification commands and one failed — %s", verified.Reason)
		} else {
			emitNotice("the harness could not finish verifying this stage — %s", verified.Reason)
		}
		switch {
		case enforceVerify:
			// Opt-in (HARNESS_VERIFY_ENFORCE=on): the measurement, not the
			// agent's account of it, decides the stage. An incomplete
			// measurement counts, because under enforcement the stage must
			// be verified and a partly measured one is not; notRun does not,
			// so a run with no plan is unaffected. Mapped onto the existing
			// exit 1 rather than a new code — what this should mean for
			// AgentRun.status is #302, and inventing an exit code here would
			// pre-empt it.
			logging.Err("verification %s and HARNESS_VERIFY_ENFORCE=on — failing the stage", verified.Status)
			stageOutcome, limit = outcomeFailed, limitNone
		case cfg.VerifyEnforce:
			logging.Warn("verification %s, but this is an intermediate workflow stage — the plan's "+
				"verification is not expected to hold until the last one, so the result is recorded "+
				"and the stage keeps its outcome", verified.Status)
		default:
			logging.Warn("verification %s but enforcement is off — the stage keeps its outcome; "+
				"the result is recorded in the termination data (HARNESS_VERIFY_ENFORCE=on to fail the stage)",
				verified.Status)
		}
	}

	// 13. Usage stats and termination log, regardless of outcome. Set
	// before the final push below so a push failure doesn't discard
	// them — the deferred writeTerminationLog fires no matter how this
	// function returns (ADR 0011: the blob is written "on exit").
	if primaryResult != nil {
		u := combineUsage(primaryResult, handoffResult)
		term = terminationBlob{
			ExitCode:      stageOutcome.exitCode(),
			Outcome:       stageOutcome.String(),
			LimitReached:  string(limit),
			HandoffStatus: red.redact(verdict.Status),
			StopReason:    red.redact(primaryResult.StopReason),
			Usage:         &u,
			Verification:  verified,
		}
		switch {
		case enforceVerify:
			// Enforcement turned the measurement into the outcome, so it
			// is also the reason — "end_turn" describes the agent's turn,
			// not why the stage failed.
			term.StopReason = "verification " + verified.Status + ": " + verified.Reason
		case providerRejected:
			// "end_turn" is what goose said; the provider's message is
			// what happened, and stopReason is the blob's free-text field
			// for it (#231).
			term.StopReason = "provider error: " + providerSummary
		case stageOutcome == outcomeRefused:
			// Likewise: the handoff's reason is what happened.
			term.StopReason = verdict.stopReason()
		}
	} else {
		term = terminationBlob{
			ExitCode:     stageOutcome.exitCode(),
			Outcome:      stageOutcome.String(),
			Verification: verified,
		}
	}
	// A failed call outranks whatever stopReason the partial result
	// carried: the turn did not end, it was cut off, and this is the only
	// field the documented blob schema has for saying why. Left alone
	// where a more specific reason was just set above, and where the
	// failure was goose dropping the connection at its native turn
	// ceiling — that is a limit, not a provider error, and
	// limitReached already records it.
	if err != nil && stageOutcome == outcomeFailed && !providerRejected && !enforceVerify {
		term.StopReason = "prompt failed: " + promptDetail
	}

	// 14. Final push (use a fresh context — the signal context may
	// already be cancelled after SIGINT)
	logging.Header("Final Push")
	pushCtx, pushCancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer pushCancel()
	pushOutcome, pushErr := emitPush(fmt.Sprintf("git push to branch %s (final)", creds.Branch), func() (git.PushOutcome, error) {
		return git.Push(pushCtx, creds, repo, creds.Branch, baseSHA)
	})
	// The closing notices ask a different question of the push than the
	// rung's counter does: not "did the remote move just now" but "is
	// this run's work on the branch at all". A final push that finds the
	// remote already up to date still means yes — the watcher put it
	// there — so only a skipped push counts as nothing to report.
	pushed := pushOutcome != git.PushSkipped
	if pushErr != nil {
		emitOutcome("stage failed — final push error: %v", pushErr)
		term.ExitCode = 1
		term.Outcome = outcomeFailed.String()
		term.LimitReached = ""
		// The push failure, not whatever ACP stop reason term already
		// carries from the completed turn above, is the actual reason this
		// stage failed — surface it instead of the stale value.
		term.StopReason = fmt.Sprintf("final push: %v", pushErr)
		return 1, fmt.Errorf("final push: %w", pushErr)
	}
	// What the run produced, counted once now that the last commit is in:
	// the closing rung says "pushed 7 commits to branch x" rather than
	// repeating the instruction it was given at the start. Counted on the
	// branch that was just pushed, which is the only history the remote
	// received — HEAD may be somewhere else entirely by now.
	if n, err := git.CommitsSince(repo, creds.Branch, baseSHA); err != nil {
		logging.Warn("count commits for the plan ladder: %v — the rung omits the count", err)
	} else {
		commitsPushed.Store(int64(n))
	}
	emitPlan("completed", "completed", "completed")

	// 15. Exit. pushed is false when the run produced no commits, so the
	// notices must not claim work landed on the branch.
	switch stageOutcome {
	case outcomeSucceeded:
		stageSucceeded = true
		if pushed {
			emitOutcome("stage succeeded — results pushed to branch %s", creds.Branch)
		} else {
			emitOutcome("stage succeeded — no changes to push")
		}
		logging.Ok("stage succeeded")
		return 0, nil

	case outcomeLimitReached:
		if pushed {
			emitOutcome("execution limit reached (%s) — handoff committed, results pushed to branch %s", limit, creds.Branch)
			logging.Ok("stage stopped at execution limit (%s) — handoff committed", limit)
		} else {
			// The handoff prompt itself only gets the runtime's native
			// per-prompt turn budget too — for a very small configured
			// maxTurns, that may not be enough for the agent to actually
			// write .konveyor/handoff.md and commit before its own turns
			// run out. Report what actually happened, not what was hoped for.
			emitOutcome("execution limit reached (%s) — no commits to push", limit)
			logging.Warn("stage stopped at execution limit (%s) — handoff prompt ran but produced no commit", limit)
		}
		return 2, nil

	case outcomeRefused:
		// The agent finished its turn and said, in its handoff, that the
		// stage did not do its work. Not a success, not the machinery
		// breaking: exit 3, and the workflow stops here (ADR 0018).
		reason := verdict.stopReason()
		if pushed {
			emitNotice("stage refused — %s; handoff pushed to branch %s", reason, creds.Branch)
		} else {
			emitNotice("stage refused — %s; no commits to push", reason)
		}
		logging.Warn("stage refused — %s", reason)
		return 3, nil

	default: // outcomeFailed
		switch {
		case hitlUnanswered && pushed:
			emitOutcome("run stopped — an ask_user question went unanswered (no human to decide); partial work pushed to branch %s", creds.Branch)
		case hitlUnanswered:
			emitOutcome("run stopped — an ask_user question went unanswered (no human to decide); no commits to push")
		case supervisorStop != "" && pushed:
			emitOutcome("run stopped by the supervisor (%s) — partial work pushed to branch %s", supervisorStop, creds.Branch)
		case supervisorStop != "":
			emitOutcome("run stopped by the supervisor (%s) — no commits to push", supervisorStop)
		case viewerCancelled && pushed:
			emitOutcome("run cancelled by viewer — partial work pushed to branch %s", creds.Branch)
		case viewerCancelled:
			emitOutcome("run cancelled by viewer — no commits to push")
		case providerRejected:
			emitOutcome("stage failed — the model provider rejected the call; no work was done")
		case enforceVerify && pushed:
			emitOutcome("stage failed — the harness's own verification %s (%s); work pushed to branch %s",
				verified.Status, verified.Reason, creds.Branch)
		case enforceVerify:
			emitOutcome("stage failed — the harness's own verification %s (%s); no commits to push",
				verified.Status, verified.Reason)
		// Ordered after enforcement to match the returned error below:
		// one failure, told the same way in both places.
		case err != nil && pushed:
			emitOutcome("stage failed — the model call failed (%s); partial work pushed to branch %s", promptDetail, creds.Branch)
		case err != nil:
			emitOutcome("stage failed — the model call failed: %s", promptDetail)
		case pushed:
			emitOutcome("stage failed — partial work pushed to branch %s", creds.Branch)
		default:
			emitOutcome("stage failed — no commits to push")
		}
		if hitlUnanswered {
			logging.Err("stage failed: ask_user question unanswered (HITL gate)")
			return 1, fmt.Errorf("stage failed: ask_user question unanswered (HITL gate)")
		}
		if providerRejected {
			logging.Err("stage failed: the model provider rejected the call — %s", providerSummary)
			return 1, fmt.Errorf("stage failed: provider error: %s", providerSummary)
		}
		if enforceVerify {
			logging.Err("stage failed: verification %s — %s", verified.Status, verified.Reason)
			return 1, fmt.Errorf("stage failed: verification %s: %s", verified.Status, verified.Reason)
		}
		if err != nil {
			// The reason reaches the AgentRun through this error, not only
			// the pod log it used to stop at (#323).
			logging.Err("stage failed: the model call failed — %s", promptDetail)
			return 1, fmt.Errorf("stage failed: prompt failed: %s", promptDetail)
		}
		logging.Err("stage failed")
		return 1, fmt.Errorf("stage failed")
	}
}

func symlinkSkillsDir(homeDir, skillsSrc string) error {
	skillsSrc, err := filepath.Abs(skillsSrc)
	if err != nil {
		return fmt.Errorf("resolve skills source: %w", err)
	}

	agentsDir := filepath.Join(homeDir, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		return err
	}

	link := filepath.Join(agentsDir, "skills")
	if info, err := os.Lstat(link); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			if target, err := os.Readlink(link); err == nil && target == skillsSrc {
				return nil
			}
			if err := os.Remove(link); err != nil {
				return fmt.Errorf("remove stale symlink %s: %w", link, err)
			}
		} else {
			return fmt.Errorf("%s already exists and is not a symlink", link)
		}
	}

	return os.Symlink(skillsSrc, link)
}

const defaultSkillsDir = "/opt/skills"

func skillsDir() string {
	if v := os.Getenv("HARNESS_SKILLS_DIR"); v != "" {
		return v
	}
	return defaultSkillsDir
}

func discoverSkills() ([]string, error) {
	pattern := filepath.Join(skillsDir(), "*/SKILL.md")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		logging.Info("no skills found at %s — proceeding without skills", pattern)
		return nil, nil
	}

	for _, m := range matches {
		logging.Info("discovered skill: %s", m)
	}
	return matches, nil
}

func resolveFromHub(cfg *config.Config, hubClient *hub.Client) (*git.Credentials, error) {
	logging.Header("Hub Resolution")

	appID, err := hub.ParseAppID(cfg.AppID)
	if err != nil {
		return nil, fmt.Errorf("invalid APP_ID %q: %w", cfg.AppID, err)
	}

	app, err := hubClient.FetchApp(appID)
	if err != nil {
		return nil, fmt.Errorf("fetch app: %w", err)
	}
	if app.Repository == nil {
		return nil, fmt.Errorf("application %q has no source repository configured", app.Name)
	}

	// Fail fast on non-git sources instead of attempting the clone and
	// failing later with a confusing go-git error (issue #143). Runs before
	// the log line below so a bad source is rejected cleanly rather than
	// surfacing later as a deep go-git clone error.
	if err := hub.ValidateSourceRepository(app.Repository); err != nil {
		return nil, err
	}
	logging.Ok("app: %s (id=%d), repo: %s", app.Name, app.ID, app.Repository.URL)

	identity, err := hubClient.FetchGitCreds(appID)
	if err != nil {
		return nil, fmt.Errorf("fetch git creds: %w", err)
	}

	creds := &git.Credentials{
		RepoURL: app.Repository.URL,
		Branch:  app.Repository.Branch,
	}
	if identity != nil {
		creds.Username = identity.User
		creds.Token = identity.Password
		creds.IdentityName = identity.Name
		// An SSH remote authenticates with the identity's key, and its
		// Password field is that key's passphrase rather than a token.
		// The username travels in the URL (git@host), so the
		// "x-access-token" default below — a GitHub HTTP convention —
		// must not be applied to it.
		if creds.IsSSH() {
			creds.PrivateKey = identity.Key
			creds.KeyPassphrase = identity.Password
			logging.Ok("git identity: %s (ssh key)", identity.Name)
		} else {
			if creds.Username == "" {
				creds.Username = "x-access-token"
			}
			logging.Ok("git identity: %s", identity.Name)
		}
	} else if creds.IsSSH() {
		// There is no anonymous SSH: without a key the clone cannot even
		// start, so say so here rather than letting the transport report
		// it as "invalid auth method" further down.
		logging.Err("git identity: none (anonymous) - an SSH remote cannot be " +
			"cloned without an identity carrying a private key")
	} else {
		// The anonymous case logged nothing at all, so a run that was
		// never going to be able to push looked exactly like a
		// credentialed one until the final push failed (#247).
		logging.Warn("git identity: none (anonymous) - pushes will fail unless " +
			"the repository allows anonymous writes")
	}

	return creds, nil
}

// parseHubTokenID extracts the Hub API token ID from config.
// Returns (0, false) when no valid token ID is available.
func parseHubTokenID(cfg *config.Config) (uint, bool) {
	if cfg.HubTokenID == "" {
		return 0, false
	}
	tokenID, err := strconv.ParseUint(cfg.HubTokenID, 10, 64)
	if err != nil {
		return 0, false
	}
	return uint(tokenID), true
}

// workflowStagePosition returns this run's 1-based stage index and the
// workflow's stage count. ok is false for standalone runs (both values
// empty) and for metadata that does not describe a position: non-numeric,
// zero, or an index past the count.
func workflowStagePosition(cfg *config.Config) (stage, count uint64, ok bool) {
	if cfg.WorkflowStage == "" || cfg.WorkflowStageCount == "" {
		return 0, 0, false
	}
	stage, err := strconv.ParseUint(cfg.WorkflowStage, 10, 64)
	if err != nil || stage == 0 {
		return 0, 0, false
	}
	count, err = strconv.ParseUint(cfg.WorkflowStageCount, 10, 64)
	if err != nil || count == 0 || stage > count {
		return 0, 0, false
	}
	return stage, count, true
}

// isIntermediateWorkflowStage reports whether the harness is running an
// intermediate (not last) stage of a multi-stage workflow. Returns false
// for standalone runs, last stages, and invalid metadata.
func isIntermediateWorkflowStage(cfg *config.Config) bool {
	stage, count, ok := workflowStagePosition(cfg)
	return ok && stage < count
}

// enforceVerification reports whether an unmet verification should decide
// this stage's outcome.
//
// The pass measures every stage, because a recorded exit code is worth having
// wherever it comes from. Failing the run on one is different: `docs/plan.md`
// describes the state of the tree AFTER the migration, so an intermediate
// stage is not expected to satisfy it yet. The execute stage hands a
// half-migrated tree on by design, and the verify skill's own Step 1 is a
// build fix loop ("Build fails: enter fix loop ... keep going until it
// compiles") — a non-zero exit at the end of execute is the workflow working.
// Enforcing there would fail the stage and stop the run (ADR 0018) before the
// stage whose job is to fix exactly that ever started.
//
// So enforcement waits for the last stage. A standalone run is its own last
// stage, and metadata that does not describe a position does not get to
// silently disable the switch the operator turned on.
func enforceVerification(cfg *config.Config, v *verification) bool {
	return cfg.VerifyEnforce && v.unmet() && !isIntermediateWorkflowStage(cfg)
}

// planPrepRung is the first rung of the plan ladder: what the workspace
// holds by the time viewers can attach. insightCount < 0 means the
// analysis was not fetched (a run without skills has no consumer for it),
// so the rung says nothing about it rather than claiming zero.
func planPrepRung(repoURL, branch string, insightCount int, red *redactor) string {
	var b strings.Builder
	b.WriteString("Prepare workspace: ")
	if repo := repoDisplayName(repoURL); repo != "" {
		b.WriteString(red.redact(repo))
	} else {
		b.WriteString("clone")
	}
	if branch != "" {
		fmt.Fprintf(&b, " on branch %s", branch)
	}
	switch {
	case insightCount < 0:
	case insightCount == 0:
		b.WriteString(", no analysis insights")
	case insightCount == 1:
		b.WriteString(", 1 analysis insight")
	default:
		fmt.Fprintf(&b, ", %d analysis insights", insightCount)
	}
	return b.String()
}

// planPushRung is the last rung of the plan ladder: where the run's work
// goes, and — once any of it has gone there — how much. Before this the
// rung read "Push results to branch x" from the first frame to the last,
// so a viewer watching the auto-commit watcher push thirty times saw a
// rung that never acknowledged a single one.
//
// pushes is how many pushes reached the remote so far. commits is how
// many commits they carried, counted once at the end: -1 means not
// counted (either too early to know, or the count failed), which is why
// the finished rung can still fall back to saying only that it pushed.
func planPushRung(branch string, pushes, commits int, done bool) string {
	where := "branch " + branch
	if branch == "" {
		where = "the run branch"
	}
	if !done {
		switch {
		case pushes == 1:
			return fmt.Sprintf("Push results to %s — 1 push so far", where)
		case pushes > 1:
			return fmt.Sprintf("Push results to %s — %d pushes so far", where, pushes)
		default:
			return fmt.Sprintf("Push results to %s", where)
		}
	}
	switch {
	case commits == 1:
		return fmt.Sprintf("Pushed 1 commit to %s", where)
	case commits > 1:
		return fmt.Sprintf("Pushed %d commits to %s", commits, where)
	case commits == 0 || pushes == 0:
		// Nothing landed: say so rather than implying the branch moved.
		return fmt.Sprintf("No changes to push to %s", where)
	default:
		return fmt.Sprintf("Pushed results to %s", where)
	}
}

// planMetaKey namespaces the harness's structured rung data inside an
// ACP plan entry's `_meta`. The numbers cannot sit beside content,
// priority and status however convenient that would be: ACP reserves
// every root field name on the types it specifies ("Implementations
// MUST NOT add any custom fields at the root of a type that's part of
// the specification. All possible names are reserved for future
// protocol versions"). `_meta` is the sanctioned slot, and PlanEntry
// carries one. The reverse-DNS key keeps us out of the way of other
// implementations extending the same entry.
const planMetaKey = "konveyor.io/plan"

// The plan*Meta builders publish each rung's facts as data beside the
// sentence, so a console can localize the rung and draw a meter out of
// it instead of parsing English (#233 item 1). `content` stays exactly
// as it was: a client that knows nothing of `_meta` is unaffected, and
// one that does falls back to the sentence whenever a field is absent.
//
// Each builder shares the helper that composes its sentence, so the two
// renderings of a rung cannot drift apart.
//
// A key the run cannot answer for is left out rather than sent as a
// zero: "no analysis insights" and "the analysis was never fetched" are
// different facts, and a reader that cannot tell them apart will report
// the wrong one. Absent means unknown; present means measured.

// planEntry builds one ACP plan entry: the sentence at the root, where
// the protocol allows it, and this rung's facts under _meta. Keeping
// the construction in one place is what makes the root-field rule
// above testable, and keeps the next rung from being added by hand.
func planEntry(content, status string, meta map[string]any) map[string]any {
	return map[string]any{
		"content":  content,
		"priority": "medium",
		"status":   status,
		"_meta":    map[string]any{planMetaKey: meta},
	}
}

// planPrepMeta is the prep rung as data: what the workspace holds by
// the time viewers can attach.
func planPrepMeta(repoURL, branch string, insightCount int, red *redactor) map[string]any {
	m := map[string]any{"rung": "prep"}
	if repo := repoDisplayName(repoURL); repo != "" {
		m["repo"] = red.redact(repo)
	}
	if branch != "" {
		m["branch"] = branch
	}
	if insightCount >= 0 {
		m["insights"] = insightCount
	}
	return m
}

// planTaskMeta is the task rung as data: which stage this is, what it
// was asked to do, and the model and turn budget it runs under.
//
// turnsUsed is always present — zero turns is a measurement, not a gap.
// The task excerpt is the cut, redacted one that the sentence quotes,
// not the whole instruction: this is a ladder rung in both renderings.
func planTaskMeta(cfg *config.Config, red *redactor, turnsUsed int) map[string]any {
	m := map[string]any{"rung": "task", "turnsUsed": turnsUsed}
	excerpt, goal := taskAndGoal(cfg, red)
	if excerpt != "" {
		m["task"] = excerpt
	}
	if goal != "" {
		m["goal"] = goal
	}
	if stage, count, ok := workflowStagePosition(cfg); ok {
		m["stage"] = stage
		m["stageCount"] = count
	}
	if model := modelDisplayName(cfg.Model); model != "" {
		m["model"] = model
	}
	if ceiling := turnCeiling(cfg, turnsUsed); ceiling > 0 {
		m["maxTurns"] = ceiling
	}
	return m
}

// planPushMeta is the push rung as data: where the run's work goes and
// how much of it got there.
//
// pushes is always present — none yet is a measurement. commits is not:
// it stays -1 until the final push counts it, and a premature 0 would
// read as "this run produced nothing".
func planPushMeta(branch string, pushes, commits int) map[string]any {
	m := map[string]any{"rung": "push", "pushes": pushes}
	if branch != "" {
		m["branch"] = branch
	}
	if commits >= 0 {
		m["commits"] = commits
	}
	return m
}

// repoDisplayName reduces a clone URL to host and path for a viewer:
// scheme, embedded credentials and a trailing .git dropped. Empty when
// the URL is empty or does not parse.
func repoDisplayName(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	name := u.Host + strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
	return name
}

// taskSummaryMaxLen bounds the task excerpt on the plan rung: one line of
// the viewer's ladder, not the whole stage prompt.
const taskSummaryMaxLen = 80

// ladderTurnSteps is roughly how many times the task rung refreshes over
// a whole turn budget. Enough for the count to look alive; few enough
// that a long run does not spend its viewer bandwidth re-sending the
// ladder. A 200-turn budget emits ~21 ladders instead of 200.
const ladderTurnSteps = 20

// shouldEmitTurn decides whether finishing turn n is worth re-rendering
// the plan ladder for. The first turn always is (it is the one a viewer
// is waiting on to know the agent started) and so is anything at or past
// the ceiling (the end of the budget, and the overrun turns that say the
// run is out of road); in between the ladder refreshes on a fixed
// stride. With no budget configured there is no scale to pace against,
// so every turn is emitted, as before.
func shouldEmitTurn(n, ceiling int) bool {
	if n <= 1 || ceiling <= 0 || n >= ceiling {
		return true
	}
	// Round the stride up, so the emit count stays at or under
	// ladderTurnSteps rather than overshooting it by up to 2x.
	step := (ceiling + ladderTurnSteps - 1) / ladderTurnSteps
	if step < 2 {
		return true
	}
	return n%step == 0
}

// bedrockVersionSuffix matches Bedrock's trailing model version
// ("…-v1:0"), which names the API contract, not the model.
var bedrockVersionSuffix = regexp.MustCompile(`-v\d+:\d+$`)

// geoPrefixes are the cross-region inference-profile prefixes Bedrock puts
// in front of a model id to say which region group serves it.
var geoPrefixes = []string{"us-gov.", "us.", "eu.", "apac."}

// modelDisplayName strips the routing envelope Bedrock wraps around a
// model id, leaving the part a viewer recognises:
// "us.anthropic.claude-sonnet-4-5-20250929-v1:0" becomes
// "claude-sonnet-4-5-20250929". The plan rung is the only place a viewer
// sees the model while a run is going, so this keeps identity — the name
// AND the snapshot date — and drops only the geo group, the vendor
// namespace and the version suffix. The full id stays on the Gateway the
// run named, and in the pod's KONVEYOR_LLM_MODEL.
//
// Only an id Bedrock itself marked is touched: one carrying a cross-region
// geo prefix or a "-vN:N" version suffix. Every other id is shown as the
// run asked for it, because a dot is a vendor namespace nowhere else —
// "gemini-2.5-pro" keeps its version, an OpenAI-compatible Gateway alias
// like "migration.production" keeps its scope, and a path-shaped ref
// (Vertex's "publishers/anthropic/models/…") is left alone entirely.
func modelDisplayName(model string) string {
	name := strings.TrimSpace(model)
	if name == "" || strings.ContainsAny(name, "/ \t") {
		return model
	}
	geo := false
	for _, prefix := range geoPrefixes {
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			name, geo = rest, true
			break
		}
	}
	if !geo && !bedrockVersionSuffix.MatchString(name) {
		return model
	}
	// Inside a Bedrock id the segment before the first dot is the vendor
	// namespace ("anthropic", "meta", "ai21"), never part of the name.
	if _, rest, ok := strings.Cut(name, "."); ok && rest != "" {
		name = rest
	}
	name = bedrockVersionSuffix.ReplaceAllString(name, "")
	if name == "" {
		return model
	}
	return name
}

// taskAndGoal is what the task rung says the run is working on: the
// excerpt of the stage instructions, and — only when nobody typed any —
// the run's declared goal instead. Quoted with different words on
// purpose: a goal is the shape of the whole job, not the instruction
// this stage was handed.
//
// Redact the whole text BEFORE the excerpt is cut: exact-match
// redaction cannot recognise a token the cutoff has split, and the
// leaked head would sit in the replay ring for every late viewer. Only
// the stage instructions are quoted — what a person typed for this run.
// The agent prompt opens with a persona ("You are a senior Java
// engineer…"), which cut to a line says nothing about the work.
func taskAndGoal(cfg *config.Config, red *redactor) (excerpt, goal string) {
	excerpt = taskSummary(red.redact(cfg.StageInstructions))
	if excerpt == "" {
		goal = taskSummary(red.redact(runGoal(cfg)))
	}
	return excerpt, goal
}

// turnCeiling is the denominator the task rung reports turns against —
// "turn 12 of N" — and the maxTurns the same rung publishes as data.
// One function because the sentence and the field must never disagree.
//
// The ceiling is the runtime's native per-prompt limit, not the
// configured budget: the prompt stops at NativeTurnLimit(maxTurns) and
// the remainder is reserved for the wind-down handoff (ADR 0011). At the
// default 200 the rung used to read "turn 170 of 200" as the run ended,
// promising 30 turns it was never going to take.
//
// Zero means the run has no declared budget, so there is no denominator
// to show and no maxTurns to publish.
func turnCeiling(cfg *config.Config, turnsUsed int) int {
	ceiling := params.NativeTurnLimit(cfg.MaxTurns)
	if turnsUsed > ceiling {
		// Past the native ceiling the handoff prompt is spending the
		// reserve, so the configured budget is the honest denominator.
		ceiling = cfg.MaxTurns
	}
	// The configured budget is not a hard stop either: the native limit
	// is enforced per prompt, and the handoff is a second prompt, so it
	// gets its own full allowance rather than the reserve the harness
	// set aside for it. At the default 200 that puts the count as high
	// as 340. Whatever the phases turn out to be, a viewer must never
	// read "turn 340 of 200" — the count is the one number here that is
	// measured rather than predicted, so the denominator yields to it.
	// Only where there is a denominator at all: an unconfigured budget
	// has none, and the count must not become its own ceiling and imply
	// a limit the run does not have.
	if ceiling > 0 {
		ceiling = max(ceiling, turnsUsed)
	}
	return ceiling
}

// planTaskRung is the middle rung of the plan ladder the harness shows
// viewers: which stage this is, what the task asks, and the model and turn
// budget it runs under. Before this the rung read "Agent works the stage
// task" for every run, which told a viewer nothing the other two rungs did
// not. The excerpt is the first line of the stage instructions, rendered
// with parameter values substituted, so it passes through the redactor
// like every other text the harness publishes — in full, before the cut.
//
// turnsUsed is the run's turn count so far: zero before the prompt is
// sent ("up to N turns"), then "turn 12 of N" as the ladder is re-emitted
// per turn. N is the runtime's native ceiling — ReserveFraction of the
// configured budget — because that is where the prompt actually stops;
// the configured budget only becomes the denominator once the wind-down
// handoff starts spending the reserve.
func planTaskRung(cfg *config.Config, red *redactor, turnsUsed int) string {
	var b strings.Builder
	excerpt, goal := taskAndGoal(cfg, red)
	stage, count, staged := workflowStagePosition(cfg)
	switch {
	case staged && excerpt != "":
		fmt.Fprintf(&b, "Stage %d of %d — agent works the task: \u201c%s\u201d", stage, count, excerpt)
	case staged && goal != "":
		fmt.Fprintf(&b, "Stage %d of %d — agent is working on: \u201c%s\u201d", stage, count, goal)
	case staged:
		fmt.Fprintf(&b, "Stage %d of %d — agent is working", stage, count)
	case excerpt != "":
		fmt.Fprintf(&b, "Agent works the task: \u201c%s\u201d", excerpt)
	case goal != "":
		fmt.Fprintf(&b, "Agent is working on: \u201c%s\u201d", goal)
	default:
		b.WriteString("Agent is working")
	}
	ceiling := turnCeiling(cfg, turnsUsed)
	var budget string
	switch {
	case turnsUsed > 0 && ceiling > 0:
		budget = fmt.Sprintf("turn %d of %d", turnsUsed, ceiling)
	case turnsUsed == 1:
		budget = "1 turn"
	case turnsUsed > 1:
		budget = fmt.Sprintf("%d turns", turnsUsed)
	case ceiling == 1:
		budget = "up to 1 turn"
	case ceiling > 0:
		budget = fmt.Sprintf("up to %d turns", ceiling)
	}
	model := modelDisplayName(cfg.Model)
	if model != "" || budget != "" {
		b.WriteString(" (")
		if model != "" {
			b.WriteString(model)
			if budget != "" {
				b.WriteString(", ")
			}
		}
		b.WriteString(budget)
		b.WriteString(")")
	}
	return b.String()
}

// taskSummaryPreambles are labels that open a framing paragraph rather
// than the work. Stage instructions that begin "Context: the app is a
// JEE6 monolith on WildFly 10" put the premise on the plan ladder and
// never say what the agent was asked to do.
var taskSummaryPreambles = map[string]bool{
	"context":       true,
	"background":    true,
	"overview":      true,
	"prerequisites": true,
	"assumptions":   true,
	"note":          true,
	"notes":         true,
}

// summaryParamKey is the parameter an Agent (or a workflow) can declare
// to say in one line what a run is for. It exists for the plan ladder:
// a standalone run with no stage instructions has nothing else to show,
// since the agent prompt is a persona and the repo and branch are
// already on the rung above.
const summaryParamKey = "summary"

// runGoal is what this run is about when nobody wrote it a task: the
// declared summary parameter, else the workflow's guide. Agent
// parameters win over workflow ones — the closer the declaration is to
// this run, the more specific it is. Empty when the run says nothing
// about itself, which leaves the rung to report only that the agent is
// working.
func runGoal(cfg *config.Config) string {
	for _, values := range []map[string]any{cfg.Params.Agent, cfg.Params.Workflow} {
		if s := stringParam(values, summaryParamKey); s != "" {
			return s
		}
	}
	return cfg.WorkflowGuide
}

// stringParam reads one string-valued parameter, matched without regard
// to case (parameter names come from user-authored YAML). A value of any
// other type is not a one-line summary and is ignored rather than
// rendered as Go's idea of it.
func stringParam(values map[string]any, key string) string {
	for k, v := range values {
		if !strings.EqualFold(k, key) {
			continue
		}
		if s, ok := v.(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// taskSummaryMarkers are the Markdown line prefixes stripped from the
// excerpt: heading, bullet and quote markers, which say how the text is
// laid out rather than what the work is.
//
// taskSummaryListMarkers are the subset that open a list item. Only
// those earn a separator when the paragraph is flattened: a blockquote
// or a heading running to a second line is wrapped prose, one sentence
// continued, and punctuating it would invent a break the author did not
// write.
const (
	taskSummaryMarkers     = "#*->"
	taskSummaryListMarkers = "*-"
)

// taskSummary returns the paragraph of text that describes the work as
// one line — the paragraph's lines joined, so hard-wrapped YAML prose is
// not cut at its first wrap — stripped of Markdown heading and list
// markers and cut to taskSummaryMaxLen runes with an ellipsis. Empty
// when the text is blank.
//
// Markers are stripped from every line, not just the paragraph's first,
// because stage instructions are routinely a bulleted list and a dash
// stranded mid-sentence reads as a typo. The items are rejoined with
// "; " from the second one on: a list flattened on spaces alone runs its
// items together into a sentence that was never written.
//
// A lone Markdown heading ("## Remediate") and a labelled preamble
// ("Context: …") are skipped in favour of the next paragraph: both are
// common openings for stage instructions and both quote something other
// than the task. When every paragraph is skippable the first one is used
// anyway — a title says more than nothing.
func taskSummary(text string) string {
	var (
		summary  string // first paragraph that describes the work
		fallback string // first paragraph of any kind
		para     strings.Builder
		lines    int
		hashed   bool // the paragraph opened with a Markdown heading marker
		listed   bool // a list marker has already opened an item here
	)
	// flush ends the current paragraph and offers it as the summary.
	flush := func() {
		if para.Len() == 0 {
			return
		}
		joined := para.String()
		// A heading marker on a paragraph that runs to several lines is
		// an oddly written sentence, not a title.
		skip := (hashed && lines == 1) || isTaskSummaryPreamble(joined)
		para.Reset()
		lines, listed = 0, false
		if fallback == "" {
			fallback = joined
		}
		if summary == "" && !skip {
			summary = joined
		}
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			flush()
			continue
		}
		marked := strings.IndexByte(taskSummaryMarkers, line[0]) >= 0
		item := strings.IndexByte(taskSummaryListMarkers, line[0]) >= 0
		if para.Len() == 0 {
			hashed = strings.HasPrefix(line, "#")
		}
		if marked {
			line = strings.TrimSpace(strings.TrimLeft(line, taskSummaryMarkers))
			if line == "" {
				// A bare marker line ("---", "###") opens nothing.
				continue
			}
		}
		switch {
		case para.Len() == 0:
			// Nothing to separate from yet.
		case item && listed:
			// The second item onwards: the marker that used to divide
			// these became the "; " that divides them now.
			para.WriteString("; ")
		default:
			// A wrapped continuation of the line above, or the first
			// item after a lead-in — one sentence either way.
			para.WriteString(" ")
		}
		if item {
			listed = true
		}
		lines++
		para.WriteString(strings.Join(strings.Fields(line), " "))
	}
	flush()
	if summary == "" {
		summary = fallback
	}
	if r := []rune(summary); len(r) > taskSummaryMaxLen {
		summary = strings.TrimSpace(string(r[:taskSummaryMaxLen-1])) + "…"
	}
	return summary
}

// isTaskSummaryPreamble reports whether a paragraph opens with one of
// taskSummaryPreambles used as a label. The trailing colon is required:
// "Context: the app is a monolith" is a label, "Context matters when
// choosing a target" is the task talking.
func isTaskSummaryPreamble(para string) bool {
	first, _, _ := strings.Cut(para, " ")
	if !strings.HasSuffix(first, ":") {
		return false
	}
	return taskSummaryPreambles[strings.ToLower(strings.TrimSuffix(first, ":"))]
}

// fetchAndWriteAnalysis writes the application's analysis insights to
// .konveyor/analysis.json in the workspace and returns how many there were.
func fetchAndWriteAnalysis(hubClient *hub.Client, appIDStr string, workDir string) (int, error) {
	appID, err := hub.ParseAppID(appIDStr)
	if err != nil {
		return 0, fmt.Errorf("invalid APP_ID %q: %w", appIDStr, err)
	}
	insights, err := hubClient.FetchAnalysis(appID)
	if err != nil {
		return 0, err
	}
	if len(insights) == 0 {
		logging.Info("no analysis results for app %s", appIDStr)
		return 0, nil
	}

	analysisDir := filepath.Join(workDir, ".konveyor")
	if err := os.MkdirAll(analysisDir, 0o755); err != nil {
		return 0, fmt.Errorf("create .konveyor dir: %w", err)
	}

	data, err := json.MarshalIndent(insights, "", "  ")
	if err != nil {
		return 0, fmt.Errorf("marshal analysis: %w", err)
	}

	analysisPath := filepath.Join(analysisDir, "analysis.json")
	if err := os.WriteFile(analysisPath, data, 0o644); err != nil {
		return 0, fmt.Errorf("write analysis: %w", err)
	}

	logging.Ok("wrote %d analysis insights to %s", len(insights), analysisPath)
	return len(insights), nil
}

// closingMessageLimit bounds what a closing message adds to the pod log.
// Enough for a summary or a provider error; a wall of text is cut, with
// its full size noted.
const closingMessageLimit = 4000

// logAgentClosingMessage writes the agent's closing message (and any goose
// notices) to the pod log, secrets redacted, and reports whether the message
// is one of goose's provider-failure texts. The log line is the only durable record of what
// the model said: the live transcript lives in the tee and dies with the
// pod, and nothing else persists assistant text. goose reports provider
// failures as assistant prose rather than RPC errors — without this a run
// that never reached the model ends "stage succeeded — no changes to push"
// with no trace of why.
func logAgentClosingMessage(r *acp.PromptResult, red *redactor) (providerError bool) {
	for _, n := range r.Notices {
		logging.Warn("goose notice: %s", red.redact(n))
	}
	full := red.redact(strings.TrimSpace(r.FinalMessage()))
	if full == "" {
		logging.Info("agent closing message: none (%d text chunks during the turn)", len(r.Chunks))
		return false
	}
	msg := full
	if runes := []rune(full); len(runes) > closingMessageLimit {
		msg = string(runes[:closingMessageLimit]) + fmt.Sprintf("… [truncated, %d bytes total]", len(full))
	}
	if r.ClosingProviderError() {
		logging.Warn("agent closing message matches goose's provider-error text "+
			"(the model call may have failed or been refused; goose ended the turn normally):\n%s", msg)
		return true
	}
	logging.Info("agent closing message:\n%s", msg)
	return false
}
