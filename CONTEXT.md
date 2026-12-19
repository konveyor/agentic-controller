# Konveyor Agentic Platform — Domain Glossary

## Core Resources

**SkillCard** — Exactly one agent capability or behavioral constraint.
The skill itself is an AgentSkills.io directory: a `SKILL.md` carrying
YAML frontmatter, optionally alongside supporting files. A SkillCard
with `type: skill` (default) is on-demand — only its name and
description are loaded at startup; the full content activates when the
agent invokes it. A SkillCard with `type: rule` is always-loaded — its
full content is injected into every agent turn. `type` lives on the CR,
never in skill content, which keeps `SKILL.md` valid against the Agent
Skills spec. A SkillCard names one of three sources: an OCI image ref,
a git source URL, or inline markdown. Only the image source resolves to
an artifact; inline is delivered as a ConfigMap and git is cloned at pod
start, so nothing is built in-cluster. An image or repository holding
several skills is addressed with `subPath`, since a SkillCard is always
one skill. Examples: "maven-migration" (skill), "no-javax-imports"
(rule). See ADR 0015.

**SkillCollection** — A named group of skills an Agent can reference in
one line. Each entry references a skill by SkillCard CR name, or names a
source directly. Grouping is separate from packaging: a collection may
gather skills from several images, and one image may hold several skills
that no collection groups. An Agent references SkillCollections to gain
access to sets of related capabilities. Examples:
"konveyor-quarkus-skills" (a collection of 15 migration skills),
"enterprise-rules" (a curated set of rules).

_Not yet true_: the controller does not create SkillCard CRs for entries
that name a source directly, though it likely should. Whether a
collection becomes the primary type users write, resolving a multi-skill
source into one generated SkillCard per skill, is an open question in
ADR 0015.

**Gateway** — An LLM service endpoint serving exactly one provider/model
combination. Each Gateway declares a provider type (e.g. `anthropic`,
`openai`, `gcp-vertex-ai`), an endpoint, credentials, and a single model
with context window size and optional tier label (for example `efficient` or
`premium`). An Agent's SkillCard reference can name tiers, and a run loads
that card only when its Gateway declares one of them. The provider type is
injected as `KONVEYOR_LLM_PROVIDER` so the harness can map credentials
to provider-specific env vars (e.g. `ANTHROPIC_API_KEY`). The controller
verifies connectivity on create/update. Gateway is Konveyor's model-selection
resource; an OpenShell gateway is a separate control-plane concept (ADR 0016).

**Agent** — A capability definition declaring what is available for
execution. References zero or more SkillCards and SkillCollections,
zero or more Gateways (each a provider/model combination permitted for
runs), a container image (carrying the agent runtime
and language toolchains), a prompt (standing instructions for how the
agent operates), and optionally a memory service for accumulating
domain knowledge across executions. An Agent does not select a
specific model — it declares which gateways are permitted, and gateway
selection happens at execution time in the AgentRun. The gateway list
is a curation constraint, presence-gated: when the Agent lists
gateways, a run's selection must be one of them (an architect can lock
an Agent to a single gateway); when the list is empty the controller
constrains nothing — the run must name a gateway itself, and what an
empty list means to a user (not yet runnable, or free choice) is a
Hub/UI concern, not the controller's. An Agent with no gateways is
still a valid, Ready template. The Agent controller validates that any
referenced Gateway CRs exist in the namespace and are Ready, and that
SkillCards/SkillCollections are ready.
Subagent delegation is a runtime concern — the agent runtime may
spawn subagents internally but this is not modeled in the CRD.
_Avoid_: conflating Agent with AgentRun — Agent is a template,
AgentRun is an invocation.

**AgentWorkflow** — A reusable workflow combining a high-level guide with
an ordered sequence of stages. Each stage references an Agent and
carries instructions. Stages execute sequentially, each getting a
fresh agent session in its own Sandbox. Cross-stage continuity comes
from committed handoff files on the shared target branch (e.g.
`.konveyor/handoff.md`). The workflow's guide provides ambient context
written as a file in the workspace so each agent understands where its
work fits in the bigger picture. An AgentWorkflow is a template —
creating one does not execute anything. A future enhancement may
introduce phases within stages for session continuity via shared PVCs.

**AgentRun** — A request to execute a single Agent with specific
selections. References an Agent, selects which Gateway to use for
this run (from the Agent's available set), carries instructions,
generic parameters (key-value pairs), and a mode (`auto` or
`approve`). The controller validates the selected Gateway, performs
`$(scope.name)` variable substitution in prompt text fields, writes
resolved parameters and execution controls to
`/run/konveyor/params.json`, creates a sandbox, and tracks status to
completion. Parameters are domain-agnostic — the controller passes
them through without interpretation. Execution limits (`maxTurns`,
`maxCost`) are set on the Agent; mode is set on the AgentRun. For
Konveyor-managed agents, Hub injects connectivity info
(`HUB_BASE_URL`, `APP_ID`, scoped API token) into the AgentRun's
env at create time; the harness resolves application metadata from
Hub at runtime.
_Avoid_: putting execution controls (turn limits, cost budgets) in
skills or in arbitrary params — these are CRD-level concerns.

**AgentWorkflowRun** — A request to execute an AgentWorkflow. References an
AgentWorkflow (or inlines the spec) and carries generic parameters,
a gateway selection, and env/envFrom. The controller orchestrates the
execution: creates an AgentRun per stage sequentially (each using the
selected gateway), all sharing the same target branch. Cross-stage
continuity comes from committed handoff files (e.g.
`.konveyor/handoff.md`). Tracks per-stage status (Pending, Running,
Succeeded, Failed).

## Personas

**Platform Admin** — Creates and manages SkillCards, SkillCollections,
and Gateways. Registers each provider/model combination as a Gateway CR
with its endpoint and credential Secret. Responsible for what
capabilities and infrastructure are available to agents.

**Architect / PM** — Creates Agents and AgentWorkflows. Defines the
workflow for how migrations (or other agentic work) should be
executed, which agents handle which phases, and what instructions
each phase receives.

**Developer** — Consumes Agents and AgentWorkflows. Selects an application,
picks an Agent or AgentWorkflow, runs it, and receives a branch with
results.

## Infrastructure

**Agent Skills** — The open skill format at agentskills.io, originally
from Anthropic and adopted across agent clients. A skill is a directory
holding a `SKILL.md` with YAML frontmatter (`name` and `description`
required, plus `license`, `compatibility`, `metadata` and
`allowed-tools`), optionally alongside `scripts/`, `references/` and
`assets/`. The field set is closed, and the `skills-ref` reference
library validates against it. Our skills are this format, and our
SkillCard and SkillCollection CRDs keep their names from skillimage
without adopting its packaging. See ADR 0015.

**Agent Sandbox** — Kubernetes SIG Apps project
(kubernetes-sigs/agent-sandbox) providing CRDs for isolated, stateful
agent workloads: Sandbox, SandboxTemplate, SandboxClaim, and
SandboxWarmPool. Single-container design. Handles pod lifecycle,
stable identity, network isolation, and warm pool pre-allocation.
The controller currently creates and watches Sandbox CRs directly;
OpenShell adoption remains deferred (ADR 0004, ADR 0016).

**OpenShell** — A secure runtime for agent workloads, with a control-plane
gateway and a per-sandbox supervisor that enforces policy and mediates
credential use. Its Kubernetes backend uses Agent Sandbox; Konveyor adoption
remains deferred (ADR 0016).
_Avoid_: equating removal of managed inference routing with removal of
credential isolation or the OpenShell gateway.

**OpenShell gateway** — The OpenShell control plane that manages sandboxes,
workspaces, providers, and policy. It is distinct from a Konveyor Gateway
and is not a one-provider/one-model resource.

**OpenShell provider profile** — A reusable definition of credentials,
authorized endpoints, and policy for accessing a service. It is not a model
selection or a per-sandbox provider instance.

**OpenShell provider** — A named instance of a provider profile with its
credential bindings and configuration. Providers are attached to sandboxes
to authorize service access; the workload selects the model for inference.
_Avoid_: using provider profile, provider, OpenShell gateway, and Konveyor
Gateway interchangeably.

**Hub** — The Konveyor application inventory and analysis engine. In
the agentic platform Hub serves two roles: (1) a CRUD gateway for
agent CRDs, exposing REST endpoints under `/hub/agent/` backed by
controller-runtime client — following the AddonHandler/ConfigMapHandler
pattern; and (2) a runtime data service that the harness calls (via a
scoped API token) to fetch application metadata, decrypted git
credentials, and analysis results — the same role Hub plays for
addons today. At AgentRun create time, Hub mints a scoped token and
injects `HUB_BASE_URL`, `APP_ID`, the token (`HUB_TOKEN`), and the
token's database ID (`HUB_TOKEN_ID`) into the AgentRun's env/envFrom,
then creates the CR. Hub does not resolve application
data at create time — the harness resolves at runtime. Hub is
fire-and-forget; it does not launch or manage agent workloads.

**Harness** — The Go binary entrypoint in the agent base image,
analogous to the addon adapter (`shared/addon/adapter`) in Hub. The
harness reads its configuration from `/run/konveyor/params.json`
(written by the controller) and environment variables. In
Konveyor-managed mode (`HUB_BASE_URL` + `APP_ID` set), the harness
acts as a Hub client: resolves the application's git URL, branch,
and decrypted credentials from Hub, clones the repo, and configures
the workspace so the agent cannot push (credentials stay in the
harness, not in the agent's env or git config). On exit, the harness
revokes its Hub API token — except in workflow stages where stages
share a token; the harness revokes only on the last stage (determined
via `KONVEYOR_WORKFLOW_STAGE` / `KONVEYOR_WORKFLOW_STAGE_COUNT` env
vars injected by the controller). The harness translates runtime-agnostic CRD values (mode, maxTurns)
to runtime-specific configuration (e.g. `GOOSE_MAX_TURNS`,
`GOOSE_MODE` env vars). It monitors ACP `usage_update` notifications
for cumulative cost and enforces cost limits via cancel-then-handoff.
Turn limits are enforced by the runtime natively; the harness
reserves 15-20% of the turn budget for a handoff prompt when the
runtime stops. On exit, the harness writes usage data, its own
verification record and a record of what it pushed (see Push Record)
to `/dev/termination-log` as opaque JSON; the
controller copies the blob to `AgentRunStatus.terminationData`
verbatim and reads exactly three keys of it — `verification.status`,
which it maps onto the `Verified` condition, `verification.commit`,
which it names in that condition's message (see Verification), and
`costCeiling`, which it maps onto the `CostCeilingEnforced` condition.
Everything else, the per-command evidence included, stays
uninterpreted.
In both modes, the harness launches the agent
runtime and pushes to the target branch on exit. The agent commits
locally; the harness pushes. The harness is domain-specific — other
platforms can provide their own harness for their use case. The
controller is agnostic to which harness the base image carries. The
`params.json` file shape and execution control semantics form the
harness contract — any harness implementation must honor them.
_Avoid_: putting execution control in skills — skills contain
knowledge and judgment; the harness controls how long, how much, and
in what mode the agent runs.

**Memory Service** — A persistent, queryable knowledge base owned by
an Agent, accessible via MCP. The agent reads from it at session
start and writes discoveries at session end. Accumulates domain
knowledge (patterns, pitfalls, API mappings) across executions,
enabling organizational learning. Each Agent has its own memory
service instance.

## Execution Concepts

**Mode** — Supervision policy for an agent execution: `auto`
(all tool calls approved automatically, headless-safe) or `approve`
(tool calls require explicit human approval via the ACP tee).
Defaults to `auto`. Set on AgentRun for standalone runs and on
individual AgentWorkflow stages for workflow runs. When `approve` is
set with no viewer attached, the tee's fail-closed policy denies all
tool calls. Who can set mode is an authorization concern owned by
Hub/UI, not the controller.
_Avoid_: `smart_approve` (goose-specific, functionally identical to
`approve` for agents that write files and run commands);
`interactive`/`non-interactive` (use `approve`/`auto` instead).

**Ask User** — Opt-in permission for the agent to stop mid-turn and
put a question to the viewers attached to the run (`ask_user` tool,
ADR 0017). Set as `askUser` next to mode: on AgentRun for standalone
runs, on individual AgentWorkflow stages for workflow runs. Defaults to
off, independently of mode, because the gate is fail-closed: a question
nobody answers within the HITL timeout fails the run, and only a run
somebody chose to watch should be able to fail that way.
_Avoid_: treating it as part of `approve` — approval gates the agent's
tool calls, asking is the agent's own initiative, and a run may want
either without the other.

**Interrogation** — A workflow stage, run before planning, in which the
agent puts to a human the decisions about the application that the
code, the parameters, and the grounding cannot settle, one at a time
and each with a recommendation, and records the answers as the
Interrogation Record. It is an ordinary stage with Ask User set, not a
stage type: the controller knows nothing about questions. Which
decisions a migration forces is domain-skill knowledge (a decision
catalog); how to interrogate is the stage skill's method; the harness
only carries the questions and answers. A run nobody answers fails at
its first question with the open decisions already on the branch. See
ADR 0023.
_Avoid_: calling the agent's opportunistic mid-plan `ask_user` calls an
interrogation — that is Ask User without the stage; "questionnaire" for
this — Hub's questionnaires are a risk-assessment instrument whose
answers are grounding for an interrogation, not its question set.

**Execution Limits** — Optional budget constraints on an agent
execution: `maxTurns` (tool-call turns) and `maxCost` (cumulative
USD). Set on Agent as defaults, overrideable per stage and per run.
Whichever limit is hit first triggers wind-down. The harness reserves
15–20% of the budget for a handoff prompt — when the primary budget
is exhausted, the harness cancels the current work and sends a final
prompt for the agent to write a handoff. Only standard ACP
`usage_update` data (`used`, `size`, cumulative `cost`) is used for
enforcement. `maxTokens` is intentionally excluded — the ACP
`usage_update` reports context-window occupancy, not cumulative
consumption, making it unsuitable as a budget metric.
_Avoid_: encoding limits in skills as LLM instructions (e.g.
`MAX_FIX_ITERATIONS`) — limits are harness concerns, not skill
concerns.

**Handoff** — The file stages hand work to each other through:
`.konveyor/handoff.md` on the target branch (ADR 0001). Each stage
appends a `## <Stage>` section; the catalog skills open it with a
`- Status:` line, the stage's own verdict on its work. The harness
reads that one line at stage end, when the stage wrote or changed the
file: `failed` ends the run `Refused` (harness exit 3,
`Succeeded=False`) and stops the workflow. The agent ends its turn
normally either way, so the ACP result alone cannot tell a refusal
from success. The limit-reached wind-down writes to the same file
(see Execution Limits).
_Avoid_: reading anything else in the handoff from the harness — the
section body is knowledge for the next stage, not execution control;
`Refused` for what the machinery broke — that is `Failed`.

**Verification** — The harness re-running the commands in the plan's
own `## Verification` section (`docs/plan.md`) after the agent's turn
and before the push, and recording what each one exited with under the
`verification` key of the termination blob (#300, ADR 0018). It
measures the work; the handoff `- Status:` line is the agent's own
claim about it (see Handoff), and the two disagreeing is the case the
measurement exists for. The verdict is `passed`, `failed`, `notRun`
(nothing to measure — a section the harness read that names nothing
scorable, no section, no plan — carrying a reason) or `incomplete`
(there was something to measure and the harness could not finish or
could not read it: commands sitting inside a fenced block, which is
dropped before parsing, are unreadable, not absent — #336). The controller
maps that one key onto the `Verified` condition on AgentRun: `True`
only from an explicit `passed`, `False` for the other three, `Unknown`
when no verdict could be read. It changes neither `phase` nor
`Succeeded`, so a run can be `Succeeded=True` with `Verified=False`;
`HARNESS_VERIFY_ENFORCE=on` makes `failed` or `incomplete` fail the
stage in the harness instead (exit `1`). `notRun` never fails a stage,
under enforcement or not — which is why the line between the two
verdicts is what the harness understood, not what it ran.
_Avoid_: treating `Verified=Unknown`, or an absent condition, as a
pass — only `VerificationPassed` is one; reading the per-command
evidence from the controller — it stays in `terminationData` for the
UI to render; `notRun` for a section whose content the harness dropped
— unreadable is not absent, and `notRun` is the verdict enforcement
ignores.

**Push Record** — What a run left on the target branch, kept under the
`push` key of the termination blob (#129): `pushed` (the remote branch
holds commits this run put there, and the record names its tip),
`noChanges` (this run added no commits to the branch, so the final push
sent nothing; commits from an earlier stage or run can still be there) or `failed` (the final push returned an error). It also carries the branch, the
commit the run started from, and how many commits the run added when
that could be counted. It is the plan ladder's closing rung kept after
the pod is gone, and the rung is built from it, so a viewer and a
consumer of the finished run are told the same thing. It is a record,
not an outcome: it changes neither the exit code nor `Succeeded`, so a
run can be `Succeeded=True` and `noChanges`. Whether that should stay a
success is ADR 0020's open question, and this is the fact it turns on.
The controller does not read it.
_Avoid_: reading an absent record as `noChanges` — absent means the
run ended before its push, or the harness predates the record; reading
any status but `pushed` as work from this run on the branch; reading
`noChanges` as an empty branch.

**Interrogation Record** — The committed file an Interrogation
produces, `.konveyor/interrogation.md`: one block per decision carrying
the evidence, the options, the recommendation, the decision, and its
source — `human`, `parameter`, `assessment`, `code`, or `assumed` — so
the plan can cite who decided what and a human can amend it in git
before planning runs. The agent writes and commits it, the harness
never does; the plan stage lists every decision in it under its key
decisions. Each block is shaped to become one decision record in the
target repository if that is where decisions end up. See ADR 0023.
_Avoid_: JSON for it — its first reader is a person; `needs-confirmation`
as a state — a decision is decided, known, assumed, or open.

**Grounding** — The read-only facts about the application that the
harness fetches from Hub and writes into `.konveyor/` before the agent
starts: analysis results today, and the application's tags and
assessment answers for an Interrogation. Grounding is uncommitted,
optional (every skill treats it as "if present"), and never interpreted
by the harness — delivering it is deterministic work; reading it is the
agent's. A different platform's harness supplies its own grounding, or
none.
_Avoid_: the harness acting on grounding content, or composing
questions from it — it delivers, the skills judge.

**Skill Content Boundary** — A skill contains knowledge and judgment
criteria. It never contains execution control. Allowed: domain
knowledge, approach guidance, quality criteria, output format,
judgment calls ("if stuck, write a handoff"). Not allowed: reading
env vars, counting iterations, branching on exit codes, running
infrastructure tools, git operations, filesystem discovery.
_Avoid_: telling the LLM to read parameters from the environment or
count its own iterations — if a program could do it deterministically,
it belongs in the harness.

## Packaging

**Default** — Curated content the platform ships and installs on enable so
it is usable and the UI is populated day one: the stage SkillCards and
SkillCollection, the migration-stage Agents, and the java-ee-to-quarkus
AgentWorkflow with its attended variant, which runs an Interrogation
first. Lives in `config/defaults/`. Defaults carry no namePrefix,
no namespace, and no Gateway references — they resolve by plain name and
install Ready without customer-specific credentials, so they are safe to
apply on every cluster. The push-sync-to-operator workflow copies this
directory verbatim into konveyor/tackle2-operator, which applies it into
the namespace where agentic is enabled.
_Avoid_: putting a Gateway or a gateway reference in a Default — Gateways
need real endpoints and credentials, which makes them a Sample, not a
Default.

**Sample** — Illustrative CRs a user copies and edits; never
auto-installed. Lives in `config/samples/`: the per-provider Gateways
(each needs a real endpoint and Secret) and a standalone example Agent and
AgentRun. Samples demonstrate the API and give a starting point.
_Avoid_: treating Samples as shipped content — nothing in `config/samples/`
is installed by `make deploy` or the operator.

## Relationships

- A **SkillCard** is one skill, from one of three sources: OCI image
  ref, git source, or inline content. Only the image source resolves to
  an artifact; the others are delivered without one.
- A **SkillCollection** groups skills, by **SkillCard** CR name or by
  naming a source directly.
- An **Agent** references zero or more **SkillCards** and zero or more
  **SkillCollections**.
- An **Agent** references zero or more **Gateways** — declaring the
  permitted set of provider/model combinations for runs. An empty set
  is unconstrained at the controller level (see the Agent entry).
- An **AgentRun** references one **Agent** and selects one **Gateway**.
  When the Agent lists gateways the selection must be one of them;
  when the Agent lists none the run may name any Gateway, which must
  exist and be Ready.
- An **AgentWorkflow** organizes work into stages. Each stage
  references an **Agent** and carries instructions.
- An **AgentWorkflowRun** references one **AgentWorkflow** (or inlines it)
  and creates **AgentRun** CRs sequentially per stage.
- At execution time, the plan's guide is written to the workspace as a
  context file. Each stage's instructions are joined with the Agent's
  prompt to form the full task for the agent runtime.
