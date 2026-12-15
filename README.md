# Agentic Controller

Kubernetes controller for managing AI agent workloads. Defines CRDs
under the `konveyor.io` API group and controllers for composing and
executing agent workloads via [Agent Sandbox](https://github.com/kubernetes-sigs/agent-sandbox).

## Overview

The controller follows the Tekton Task/TaskRun pattern: an **Agent**
declares what is available (skills, gateways (provider/model combinations), container image,
prompt, typed parameters) and an **AgentRun** supplies concrete values
(gateway selection, parameter values, instructions) to trigger execution.

The controller is domain-agnostic. It does not call Hub, Backstage, or
any inventory system. Parameter values are opaque — the controller
validates and passes them through. The creator of the AgentRun (UI, CLI,
CI pipeline) resolves application metadata before creating the CR.

### CRDs

| CRD | Purpose |
|-----|---------|
| **SkillCard** | One skill or rule, from an OCI image, a git repository, or inline content. Assembled into `/opt/skills/{name}/` at pod init, where `{name}` is the skill's own frontmatter name. |
| **SkillCollection** | Group of skills. Points at an OCI image holding several, in which case the controller writes a SkillCard per skill it finds, or references existing SkillCards. |
| **Gateway** | LLM service endpoint serving one provider/model combination. |
| **Agent** | Template declaring available skills, gateways, container image, prompt, and typed parameters. |
| **AgentRun** | Execute a single Agent with specific values. Creates an Agent Sandbox. |
| **AgentWorkflow** | Ordered sequence of stages, each referencing an Agent. |
| **AgentWorkflowRun** | Execute a workflow. Creates AgentRuns sequentially per stage. |

### Key design decisions

- **Agent Sandbox** is a hard dependency for workload execution
- **Git credentials** stay in the entry point — the agent does not receive
  push credentials
- **Skills** are Agent Skills directories, delivered as ordinary OCI images
  mounted via ImageVolumes (K8s 1.33+), git clones, or inline content
- **Workspaces** are ephemeral — git is the persistence layer
- **ACP over HTTP** (via `goose serve`) provides real-time observability
  and human-in-the-loop interaction
- **Hub** provides curated REST endpoints for the UI

See `docs/adr/` for the full set of architecture decision records.

## Authoring images and skills

- [Create an agentic base image](docs/agent-base-images.md) — extend
  `agent-base`, build language images, publish them, and understand the
  harness contract.
- [Create a SkillCard image](docs/skill-card-images.md) — author, validate,
  package, publish, and reference skills and rules.

## Getting started

See [docs/getting-started.md](docs/getting-started.md) for a
step-by-step guide to deploying the controller, configuring a Gateway
with LLM credentials, and creating your first AgentRun.

## End-to-end testing

See [test/e2e/README.md](test/e2e/README.md) for Kind setup and commands for
the full pipeline, skill delivery, workflow reconciliation, and Go E2E suites.

## Project structure

```
agentic-controller/
  api/v1alpha1/           CRD type definitions (Go structs)
  api/skill/              Agent Skills frontmatter parsing and validation
  internal/controller/    Controller implementations
  internal/skills/        Skill assembly, and SkillCard materialization
  cmd/skill-loader/       The init container and enumeration Job binary
  config/defaults/        Curated content the operator installs on enable
                            (skill catalog, stage Agents, AgentWorkflow) —
                            applied verbatim, so no Gateways or gateway refs
  config/samples/         Illustrative CRs you copy and edit (per-provider
                            Gateways, a standalone Agent + AgentRun) — never
                            auto-installed
  docs/                   Documentation (getting started, entry point contract, API specs)
  docs/adr/               Architecture Decision Records
  harness/                In-pod entry point: git lifecycle, parameter delivery, ACP tee
  skills/                 Agent Skills directories:
    plan, execute,          shipped in the bundle image built by
    verify,                 skills/Containerfile; a SkillCard selects
    javaee-to-quarkus         one of them via subPath
    rgctl, rgctl-migrate,   vendored from github.com/rgctl/rgctl (MIT) by
    rgctl-review,             hack/vendor-rgctl-skill.sh — re-run it to
    rgctl-vuln                move to a new tag, do not hand-edit
    grill-me,               contributor skills for developing ON this
    grill-with-docs,        repo — deliberately not in the bundle image
    submit-pr
    examples/               SkillCard fixtures (not shipped)
    Containerfile           builds the skill bundle image
  CONTEXT.md              Domain glossary
  AGENTS.md               Agent-facing instructions
```

## Platform requirements

- Kubernetes 1.33+ — the ImageVolume gate is beta and **off by default**
  on 1.33–1.34, on by default from 1.35, GA in 1.36
- OpenShift 4.20+
- Agent Sandbox v1.0.x
- containerd 2.1+ or CRI-O 1.31+ — image volumes are mounted by the
  kubelet through the CRI, and `cri-dockerd` does not implement them
- amd64, for the published controller and `agentic-controller-agent`
  images; an arm64 cluster needs both built locally (see
  [Running on arm64](docs/getting-started.md#running-on-arm64)). The
  skill bundle is multi-arch as of `:latest`; release tags through
  `v0.11.0` are amd64-only

## Related projects

| Project | Role |
|---------|------|
| [konveyor/enhancements](https://github.com/konveyor/enhancements) | Enhancement proposals |
| [konveyor/tackle2-hub](https://github.com/konveyor/tackle2-hub) | Application inventory, curated REST API for agent resources |
| [konveyor/tackle2-ui](https://github.com/konveyor/tackle2-ui) | Web UI |
| [kubernetes-sigs/agent-sandbox](https://github.com/kubernetes-sigs/agent-sandbox) | Sandbox CRDs for agent workloads |
| [agentskills.io](https://agentskills.io) | The skill format our skills are written in |
| [NVIDIA/OpenShell](https://github.com/NVIDIA/OpenShell) | Secure runtime under evaluation; adoption deferred |

## Contributing

Read `AGENTS.md` for project conventions. Use the skills in `skills/`
for design workflows — `grill-with-docs` for stress-testing designs
against the domain model.

## Code of Conduct

Refer to Konveyor's Code of Conduct [here](https://github.com/konveyor/community/blob/main/CODE_OF_CONDUCT.md).

## Controller diagnostics

See [controller memory diagnostics](docs/controller-diagnostics.md) for continuous
metrics capture, periodic memory logs, and opt-in heap profiling during OOM
investigations.
