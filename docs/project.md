# Project & Maintainer Setup Guide

This guide walks repository maintainers through initializing SwarmOS, configuring `.swarm/config.yaml` and validation rules, authoring and approving `WorkUnit` issues, and setting up GitHub repository protections.

---

## 1. Initialize and Commit the Harness

Install a resource-CLI-compatible `swarm` release from [**GitHub Releases**](https://github.com/supernovae/SwarmOS/releases/latest). For Linux restore, install the archive's pure-Go `swarm-restore-helper` next to `swarm`:

```bash
mkdir -p "$HOME/.local/bin"
install -m 755 swarm swarm-restore-helper "$HOME/.local/bin/"
```

Until a compatible release is published, use `make install` from this source checkout. On Linux it installs both executables from the same checkout; the default destination is `$HOME/go/bin`. Custom build and installation directories are supported:

```bash
make build BIN_DIR="./build output"
make install GOBIN="$HOME/.local/bin"
```

Keep the installation directory on `PATH`. For CLI-only use, `go install github.com/supernovae/swarmos/cmd/swarm@<compatible-release>`, `go install ./cmd/swarm`, or `go build -o swarm ./cmd/swarm` remain supported; these commands do not supply the Linux restore helper. Then run `swarm repo init` inside your repository checkout:

```bash
swarm repo init --sync-labels
swarm repo doctor
```

`swarm repo init` detects your project stack (`Go`, `Rust`, `Python`, or `TypeScript/JavaScript`) and scaffolds:

| Path | Role |
| :--- | :--- |
| `.swarm/config.yaml` | Default agent, `plan_mode` (`auto\|agent\|interactive`), plan review gate, lease TTL/renewal limits, role routing, collaborator allowlists, and allowed agent harnesses. |
| `.swarm/goals.md`, `rules/`, `skills/` | Optional project goals, rules, and task-specific skills. |
| `.swarm/project.md`, `architecture.md`, `conventions.md` | Space for project-specific context. Configure build and test commands in the required checks. |
| `.swarm/workflows/{feature,bugfix,refactor}.yaml` | Role prompt recipes for feature delivery, bug fixes, and refactors. |
| `.swarm/prompts/{planner,reviewer,developer,tester}.md` | Role contracts defining what each phase reads and produces. |
| `.swarm/contracts/{workunit,artifact}.schema.json` | JSON Schemas (Draft 2020-12) for validating issues and artifacts. |
| `.swarm/validation/required-checks.yaml` | Required check commands and protected-path globs enforced before submission. |
| `AGENTS.md` | Agent quick reference. If your repository already has an `AGENTS.md`, init appends a short SwarmOS section between `<!-- swarm:harness:start -->` and `<!-- swarm:harness:end -->` markers and only ever rewrites that section. If `AGENTS.md` or `CLAUDE.md` is a symlink, for example `AGENTS.md -> CLAUDE.md`, init leaves the link in place and writes the section once into the file it points to. The link must be relative and lead to a regular file inside the repository; links that leave the repository (even briefly), point into `.git/` or `.swarm/`, or lead to a directory, special file, or missing file stop init before it writes anything. Task worktrees follow the same rule, so a linked pair gets a single temporary task pointer. |
| `.github/ISSUE_TEMPLATE/{swarm-workunit,swarm-community,swarm-feature,swarm-bugfix,swarm-refactor}.yml` | Preset GitHub Issue Forms for structured draft WorkUnits (`swarm:draft`) and community bug/idea intake (`swarm:community`). Your issue chooser settings (`config.yml`) stay yours. |
| `.github/workflows/swarm-validate.yml` | Consumer CI workflow running your repository checks against the trusted base commit. It is a separate workflow file; init never edits your other workflows. |
| `.claude/commands/swarm-*.md` & `.opencode/commands/swarm-*.md` | `/swarm-plan`, `/swarm-review`, `/swarm-implement`, `/swarm-validate`, `/swarm-project-plan`, and `/swarm-onboard` slash commands. |

> [!TIP]
> - `swarm repo init` pins generated automation to the swarm you run it with (a `v0.6.0`+ release, or the exact commit of a clean source build); a build with uncommitted changes keeps your existing pin. Rerun it after upgrading swarm to update untouched generated files; files you edited, and existing files SwarmOS did not generate, are kept and listed. `.swarm/managed.json` records what init generated. Commit the reviewed `.swarm/`, `.github/`, `.claude/`, and `.opencode/` files to your default branch before approving work.
> - `swarm repo init --sync-labels` provisions local issue forms and `swarm:*` labels, including `swarm:parent`. Review repository issue forms and maintainer permissions in GitHub Settings; run `swarm repo doctor` to check setup.
>
> When upgrading, install a resource-CLI-compatible binary and review the generated workflow, slash-command instructions, and immutable pin together. Existing generated files are preserved by default; update the relevant tracked copies deliberately rather than using blanket `--force` scaffolding.
---

## Consumer CI and release administration

With a compatible installed release or explicit compatible pin, `swarm repo init` generates `.github/workflows/swarm-validate.yml` configured for your repository's default branch and language toolchain (`Go`, `Node 24`, `Python 3.13` with `pytest`/`ruff`, or `Rust` with `clippy`), then runs `swarm repo validate --base "$BASE_SHA"` against the pull request or push base SHA. This checkout-only CI command needs a trusted full base commit but no issue claim or task artifacts.

Maintainers can change protected policy in their own pull requests without the check getting in the way. When the author has write, maintain, or admin access and the branch lives in your repository, the workflow runs `swarm repo validate --protected-paths report`: it lists each changed protected file in the job summary, notes when `.swarm/` policy changed (approved WorkUnits then need `swarm issue approve` again after merge), and still runs every required check. Agent branches (`swarm/...`), fork pull requests, and other authors keep strict enforcement. The one exception is an agent pull request for a WorkUnit you approved with `allow_harness_changes: true`. When the head branch `swarm/issue-<N>-...` lives in your repository, a step that runs only the trusted validator reads issue #N's authoritative swarm state. It accepts the protected changes only when that state still approves the unchanged WorkUnit and its plan gate, records this pull request at exactly the head being checked, and the `.swarm/` policy at the target branch matches the policy approved for the task. Pull request titles, bodies, labels, and comments never grant the exception, and fork pull requests are always enforced. The step that runs your checks gets no token.

For repositories that mirror SwarmOS's own release and security setup:
- **Release workflow (`release.yml`)**: Runs the lint, vulnerability, and Linux/macOS test matrix for the tagged commit (Windows binaries are cross-compiled; Windows tests are paused for now), verifies the semantic version tag is reachable from the default branch, and publishes through the `release` GitHub Environment. Configure required reviewers and tag protection rules on that environment in GitHub Settings.
- **Dependency Review (`security.yml`)**: Requires GitHub's [dependency graph](https://docs.github.com/en/code-security/how-tos/secure-your-supply-chain/secure-your-dependencies/enable-dependency-graph) to be enabled under **Settings → Advanced Security** (along with Dependabot alerts).

---

## 2. Configure Approved Agents (`.swarm/config.yaml`)

Start with one Codex login for all four roles on a supported Linux worker:

```yaml
version: 1
default_agent: codex
default_gate: agent
execution:
  mode: isolated
  backend: native
lease:
  duration: 4h
  renewable: true
  max_renewals: 3
  validation_repair_limit: 1
security:
  require_ready_label: true
  ready_label: swarm:ready
  require_isolation: true
agents:
  codex:
    binary: codex
    roles: [planner, reviewer, developer, tester]
```

Sign in through the selected harness on the worker, then run `swarm repo doctor`. Isolated adapters use coordinator-selected permissions; agent entries can choose a model and roles, while arbitrary `args`, environment forwarding, and sandbox overrides are rejected. For optional offline containers, select `execution.backend: oci` and follow the [OCI setup](../SECURITY.md#optional-oci-backend).

`lease.validation_repair_limit` is optional. It sets how many developer repair rounds `swarm issue work` and `swarm pr work` may start after the trusted checks fail: omission gives one round, and zero disables automatic repair. See [Repair brief for failed validation](developer.md#repair-brief-for-failed-validation).

How agent configuration works:
- **Explicit allowlist**: Only entries under `agents:` can be selected. Each entry can configure `binary`, `harness` (`claude`, `codex`, `omp`, or `opencode`; defaults to the entry name), `args`, `model`, allowed `roles`, permitted `env` variables, and reviewer sandbox settings.
- **Precedence**: Role-specific CLI flag (`--planner-agent`, `--reviewer-agent`, `--developer-agent`, `--tester-agent`) $\rightarrow$ generic `--agent` $\rightarrow$ `roles.<role>` $\rightarrow$ `default_agent`.
- **Maintainer-controlled approvals**: When `security.require_ready_label` is `true`, an issue must be approved by a user with repository write/maintain/admin permissions via `swarm issue approve <issue>` (or `swarm issue create --ready`) before any worker can claim it.

### Agent run budgets

Give slower workers more time through approved execution policy:

```yaml
execution:
  mode: isolated
  backend: native
  agent_timeout: 90m
  role_timeouts:
    developer: 2h
    reviewer: 45m
```

Both settings accept positive Go durations such as `30m` or `2h30m`. The optional `role_timeouts` map accepts `planner`, `reviewer`, `developer`, and `tester`; a role override takes precedence over `agent_timeout`. Omitted settings give unattended agents 60 minutes. Invalid settings fail `swarm repo doctor` and `swarm repo validate`.

Native Codex and harness-tools Bubblewrap interactive sessions count cumulative agent working time, excluding coordinator prompts waiting for your next instruction. A separate four-hour wall cap continues during input waits. Interactive OCI sessions use a four-hour wall cap without idle exclusion; an explicit timeout shortens that cap when smaller. Unattended OCI uses the configured timeout or the 60-minute default.

Run `swarm repo doctor` to see each role's budgets for your local configuration. Actual runs load policy from the approved base commit; editing a candidate checkout cannot change it. Coordinator limits can shorten these budgets. Required-check deadlines and individual tool-call deadlines remain separate.

SwarmOS warns once shortly before a deadline, naming the role and remaining time. The warning lead is two minutes, or ten percent of the budget when shorter. Interactive warnings appear in the terminal. For manual recovery after a timeout, see [Recovering from an Interrupted Run](developer.md#recovering-from-an-interrupted-run).

### Give each role the guidance it needs

Put repeatable checks in `.swarm/validation/required-checks.yaml`. Use project guidance for facts and decisions that help an agent choose the right approach, such as where an implementation lives or how to tell whether two tasks have a real dependency.

To supply a skill, commit a Markdown file under `.swarm/skills/`. Keep the reusable body focused and use a short `description` so other roles can decide whether to open it. Add selectors when a role and workflow need the body at launch.

```yaml
---
description: Verify the API compatibility fixtures.
roles: [tester]
workflows: [feature]
---
```

SwarmOS includes the body when the selectors match and otherwise links to an on-demand copy. Both come from the WorkUnit's approved commit. The active pointer in `AGENTS.md` or `CLAUDE.md` leads to that bundle and is removed before checkpointing. Your team's own instructions stay in place. Tester bundles also include a starter acceptance block populated from the approved WorkUnit.

Run `swarm repo init --dry-run` to review updates to built-in prompts. Existing customized files remain available for review and merge.

### Shared defaults and personal choices

Keep team defaults in the project root's `.swarm/config.yaml`: agent presets under `agents`, role assignments under `roles`, and the worker environment under `execution`. Commit changes before approving tasks; existing tasks need fresh approval to adopt updated policy. Set `security.require_isolation: true` to require isolated workers.

For teams planning in an existing agent session, set `plan_mode: interactive` so tasks can be claimed without launching a planner. Write the plan in the assigned worktree and record it with `swarm issue stage <issue> --phase plan`.

Developers choose from those presets with `--agent` or a role flag such as `--developer-agent`. Use `--headless=false` for pairing, or the default headless mode for automation. `SWARM_EXECUTION_MODE` selects a mode for your shell or CI job within project policy. The user-level `~/.config/swarm/node.yaml` describes worker capabilities for task matching; agent permissions belong in the project presets.

For a `trusted-local` Codex setup, for example, add named presets to your existing `agents` map:

```yaml
agents:
  codex-pair:
    harness: codex
    binary: codex
    roles: [developer, tester]
    args: ["--sandbox", "workspace-write", "--ask-for-approval", "on-request"]
  codex-worker:
    harness: codex
    binary: codex
    roles: [developer, tester]
    args: ["--sandbox", "workspace-write", "-c", 'approval_policy="never"']
```

Choose `--developer-agent codex-pair --headless=false` to pair, or `--developer-agent codex-worker` for unattended work. The worker preset keeps Codex's workspace sandbox enabled and turns off approval prompts. SwarmOS places `args` before the driver's subcommand, so use options accepted in that position. See the [Codex CLI reference](https://developers.openai.com/codex/cli/reference) for permission options.

Provider authentication belongs to the harness. The current `trusted-local` launcher accepts model credential variables listed in `agents.<name>.env`; keep their values in your shell or CI secret store. Isolated adapters use harness-owned login directly, without those environment presets. Leave `model` unset for harness selection, or declare the project's model choice in its agent entry. The [worker guide](developer.md#choose-where-agents-run) explains the available setup paths.

### Checkpoint commit messages

Readable task commits make PR review and Git history easier to follow. SwarmOS uses the approved issue title and issue number as the commit subject, with a `Repair validation:` prefix for automated repairs and `Finalize:` for remaining changes checkpointed during submission. Subjects are kept to 72 bytes, preserving Unicode characters and the issue reference.

Choose the amount of context in `.swarm/config.yaml`:

```yaml
commit_message:
  detail: concise
```

- **`concise`** (default when omitted): a subject only, such as `Add backlog export (#15)`.
- **`detailed`**: the same subject plus the approved objective and a summary of files actually staged in that commit. The body includes up to 20 files, with an overflow count; long objectives and paths are shortened.

This setting applies to commits created by `swarm issue work`, `swarm issue stage --phase implement`, and `swarm issue submit`. Messages are derived from task context and Git changes without an additional model call. Commit the configuration before approving tasks: running tasks use the setting from their approved base, not edits in the candidate worktree. Existing commits are never renamed or amended.

---

## 3. Create, Lint, and Approve WorkUnit Issues

You can create structured WorkUnits from the GitHub Issue Form (`swarm:draft`), fenced YAML blocks, external `.swarm/workunits/<id>.yaml` references, roadmap files (`swarm repo plan --from <file> --apply`), or the CLI. Community members can submit bugs, ideas, and feedback through the **Community report** form (`swarm:community`), which remains intake until a maintainer scopes and approves a WorkUnit.

Optional for organization repositories: use `swarm issue parent create --epic --title "Roadmap" --body-file ROADMAP.md` or `swarm repo plan --from ROADMAP.md --apply --epic` to request the Epic issue type. `swarm issue epic create` remains a compatibility alias for typed creation.

```bash
# Create a standalone non-executable parent issue (requires maintainer/admin permission)
swarm issue parent create \
  --title "HTTP Client Resilience Roadmap" \
  --body-file plans/http-resilience.md

# Create a draft child WorkUnit linked as a native sub-issue of parent #10
swarm issue create \
  --parent 10 \
  --title "Add retry policy" \
  --objective "Retry transient HTTP failures" \
  --constraint "Preserve the public client API" \
  --acceptance "Retries 429 responses within the configured limit" \
  --workflow feature --gate human

# Validate the child issue schema and approve its revision for execution
swarm issue lint 42
swarm issue approve 42
```

On GitHub, `swarm issue create --depends-on 7,8` also adds native blocked-by links so prerequisites appear on the issue. The WorkUnit body remains the source of dependency truth; later body edits are not synchronized automatically.

Approving a child WorkUnit records its canonical WorkUnit digest, `.swarm/` policy digest, and trusted base SHA in Git state and applies the `swarm:ready` label. Parent issues (`swarm:parent` or `type: Epic`) are non-executable planning containers: they cannot be approved or claimed directly.

To split an existing multi-item WorkUnit issue into linked `swarm:draft` child sub-issues, run:

```bash
swarm issue decompose 42 --sequential
```

Decomposition mirrors dependencies as native blocked-by links and orders sub-issues in decomposition order. If either projection fails, the command warns and still reports the created issues. Hierarchy-link failures still stop the command.
---

## Validation policy and protected paths

Under native Linux validation, child-process stdout and stderr may be missing, or process capture may report `EPERM`. Write test output to files so you can inspect the results when capture fails. In an observation with Codex CLI 0.166.0, Node's `spawnSync` returned status 0 together with an `EPERM` error: a Node child's output was empty, while a shell child's output was captured alongside the same error. The denied `shutdown` call tracked in [#370](https://github.com/supernovae/swarmos/issues/370) is a suspected cause; it has not been confirmed.

`.swarm/validation/required-checks.yaml` defines the checks and protected paths that every task must satisfy:

```yaml
required_checks:
  - name: fmt
    command: unformatted=$(gofmt -l .) || exit 1; if [ -n "$unformatted" ]; then printf '%s\n' "$unformatted"; exit 1; fi
    timeout: 2m
  - name: build
    command: go build ./...
    timeout: 5m
  - name: test
    command: go test ./...
    timeout: 30m
  - name: lint
    command: go vet ./...
    timeout: 5m
protected_paths:
  - .github/workflows/**
  - .swarm/config.yaml
  - .swarm/validation/**
  - .swarm/contracts/**
  - .swarm/prompts/**
  - .swarm/workflows/**
```

During `swarm issue validate` and `swarm issue submit`, SwarmOS reads `required-checks.yaml` from the **approved base commit** rather than the candidate worktree, so a task cannot pass validation by weakening its own check commands or protected-path rules. Protected-path patterns use Go's `filepath.Match` syntax, where `*` stays within one directory. A `**` path component matches any number of directories: `**/.gitattributes` covers `.gitattributes` at the root and in every subdirectory, `a/**/b.yaml` covers `a/b.yaml` and `a/x/y/b.yaml`, and `dir/**` covers `dir` and everything below it. Negation (`!pattern`) and other gitignore features are not supported. Validation stops with an error naming any pattern it cannot parse, such as `[`. When a maintainer intentionally authors a task that updates `.swarm/` or `.github/workflows/`, set `allow_harness_changes: true` in that issue's WorkUnit before approving it.

For Go repositories, `swarm repo init` writes the `fmt`, `build`, `test`, and `lint` checks shown above. The `fmt` check fails when `gofmt -l` lists any file. Other stacks get `build`, `test`, and `lint` from their own toolchain.

`swarm repo doctor` compares the `run:` steps in `.github/workflows/*.yml` and `*.yaml` with these checks. When a workflow runs gofmt, `go vet`, staticcheck, golangci-lint, eslint, `prettier --check`, ruff, `black --check`, `cargo fmt --check`, or `cargo clippy` and no required check runs the same tool, doctor prints a `WARN` naming the workflow and command, with a suggested entry you can paste into `required_checks`. These warnings never fail doctor, and doctor never edits the policy: adding a check stays a maintainer change on the default branch. Doctor reads the commands as written. It does not follow `make` targets, scripts, reusable workflows, or `${{ }}` expressions, so a tool that only runs inside one of those is not reported.

### Scoping checks by diff and tier

Large repositories can keep local agent feedback fast without sacrificing full PR coverage in CI by adding optional `tier`, `scope`, and `paths` fields to entries in `required_checks`:

- **`tier: local | ci`** (defaults to `local`): `local` checks run during task work, `issue validate`, `issue submit`, and CI; `ci` checks are deferred during local task loops and run in `swarm repo validate` (CI).
- **`scope: all | paths | affected`** (defaults to `all`):
  - `paths` runs the check only when at least one modified file matches `paths` (using the same `**` glob syntax as `protected_paths`).
  - `affected` narrows Go `build`, `vet`, `staticcheck`, and `test` commands to changed Go packages plus their direct (one-hop) importers in the module, and skips Go checks altogether on documentation-only changes while still enforcing `protected_paths`.

### Build caches and who can write them

SwarmOS keeps compiled output between runs so agents and validation do not rebuild from scratch every time. It owns these caches itself, under your user cache directory (for example `~/.cache` on Linux), and never uses your own `GOCACHE` or ccache directory. Each repository gets its own key, a hash of its Git directory, so every worktree of one repository shares a cache and unrelated repositories never do.

| Cache | Path under the user cache directory | Written by | Read by |
| --- | --- | --- | --- |
| Agent | `swarm/agent-build/<repository key>/<ecosystem>` | Developer, tester and resolver runs | The same agent runs |
| Validator | `swarm/validate-build/<repository key>/<ecosystem>` | Warm-up of the approved base only | Candidate validation on Bubblewrap, through a discarded write layer |

The cached ecosystems are Go (`GOCACHE`), Rust (`CARGO_TARGET_DIR`), and C/C++ (`CCACHE_DIR`). .NET, Gradle and Maven are not cached yet, because their cache homes also hold credentials. Planner and reviewer runs are read-only and get a fresh scratch cache.

The two caches are never shared. Agent sandboxes never see the validator cache, and validation never reads an agent cache, so nothing an agent builds can reach the checks that judge its work.

Validation runs candidate code, which is untrusted, and build caches do not verify their entries when they read them. So candidate code never writes a persistent cache:

- **Warm-up.** On Bubblewrap with overlay support, the first validation at a new approved base commit warms recognized Go commands on a clean checkout of that base, with the validator cache writable. Go test commands use an empty test selection (`-run '^$'`); Go build and vet commands run unchanged, and other commands are skipped. A `.warm-<base commit>` file in the repository's cache directory records that this ran. A failing base check is noted in the report and never changes the candidate's result.
- **Bubblewrap.** Candidate checks see the warmed cache read-only, with a temporary write layer that is thrown away when the check exits.
- **Codex native and host checks.** These include trusted-local execution and `swarm repo validate` on CI runners. Checks within a single validation run share a disposable scratch cache—priming Go build artifacts once before running concurrent Go checks—and discard that cache when validation finishes.
- **OCI.** Validation and worker containers get no build cache.

If a cache directory cannot be prepared safely, for example because it is a symlink, writable by other users, or inside the worktree, that run uses a fresh scratch cache instead. The older validator cache at `swarm/go-build/<repository key>` moves to `swarm/validate-build/<repository key>/go` the first time validation runs.

The coordinator registers managed cache and temporary-storage use before access and keeps the registration live through execution and output collection. Applied cleanup and automatic maintenance can recover an interrupted use when the coordinator recorded every consumer inside a local Bubblewrap PID namespace with `--die-with-parent`, and both the coordinator and every recorded namespace have ended. Native, mixed, unknown and legacy uses remain pending. The storage report reads this evidence without clearing it or deleting caches.

Because Rust's `CARGO_TARGET_DIR` points at the agent cache, agent runs do not leave a `target/` directory in the workspace, and concurrent runs for one repository wait on Cargo's build-directory lock. Use the preview-first cleanup command below to reclaim admitted idle storage.

**Adding an ecosystem:** add an entry to `buildCacheEcosystems` in `internal/sandbox/build_cache.go`, using an environment variable that names only a build-output directory, never a credential or dependency home, and extend `TestBuildCacheTableSafety`. Ecosystems whose cache home holds credentials stay deferred.

**Changing who can write:** every validator mount is chosen by `ValidatorCacheMounts`, and whether warm-up runs is chosen by `ValidatorCacheReusable`, both in `internal/sandbox/build_cache.go`. Any change that lets candidate code write a shared cache needs a maintainer decision and an update to `SECURITY.md`.

### Inspecting managed storage

Use `swarm storage report` to see managed cache directories, repository worktrees and branches, shared Git objects, and scratch candidates without changing them. The report summarizes counts and observed sizes by resource class, including unindexed cache directories and orphan repository keys. Add `--details` to list each resource and its evidence.

```bash
swarm storage report
swarm storage report --details
swarm storage report --json
swarm storage report --repo owner/repo
swarm storage report --root /path/to/checkout
```

Repository selection narrows the repository inventory; cache and scratch discovery remains host-wide under Swarm's user-cache directory and the effective temporary directory. The command also works outside a checkout and does not create a missing repository registry.

Logical bytes describe file sizes. Allocated bytes describe observed filesystem blocks, with shared inode identities counted once in the snapshot aggregate. Neither number promises space savings: hardlinks, sparse files and shared Git objects can overlap. Branches have no independent byte total. Filesystem reads may update operating-system access times.

When an inventory accounting limit is reached, exact byte totals may be unavailable and observed totals remain lower bounds. This does not make durable use evidence incomplete. Idle caches can still be reclaimed after complete use coverage and authoritative retention checks, including a fresh check under exclusive admission. Automatic maintenance still requires observed usage above its soft target.

A report marked `complete=false` includes the available observations and the reasons it stopped. Missing usage and use evidence appear as unknown. A scratch prefix or missing repository does not prove abandonment; these candidates remain unknown. The command has no apply option. Authoritative issue registrations can keep missing worktrees visible; active attempts and pending revisions block those resources. GitHub inspection reads pinned state objects already available locally and never fetches missing objects. Completed merged worktrees become advisory candidates only after their registered branch, index and files pass bounded inspection. PR evidence is read once per repository through a bounded traversal. Repository retention eligibility remains unknown where authoritative claim, submission or complete worktree evidence is unavailable.

### Automatic cache maintenance

Swarm keeps managed caches near a shared host budget so a node working across many repositories can reuse builds without growing indefinitely. Coordinator commands check before and after issue/PR work, stage and validation, repository validation, and node runs. A node pool also checks after each job. The checks share a durable host throttle: with the defaults, cache inventory runs at most once every 30 minutes, with a 60-second pass deadline. Failed attempts also wait for the next interval. There is no background service.

Configure maintenance in the operator's node profile (`~/.config/swarm/node.yaml`, or an absolute profile path selected by `SWARM_NODE_CONFIG`):

```yaml
storage:
  cache_target_bytes: 42949672960
  inactive_retention: 336h
  low_free_bytes: 5368709120
  low_free_percent: 10
  maintenance_interval: 30m
  warning_interval: 10m
```

These are the defaults: a 40 GiB aggregate soft target, a minimum idle age of 14 days, and a low-space threshold of the larger of 5 GiB or 10% of filesystem capacity. Bytes and durations must be positive; percentages must be greater than zero and at most 100. Repository configuration cannot change these settings. Invalid storage settings disable automatic removal and print a diagnostic; `swarm node status` reports configuration errors for inspection.

Automatic removal covers managed agent and validator build caches (including Go, Rust and C/C++) and dependency caches. It chooses the oldest durable last-use records first, only after complete use coverage proves all registered consumers finished. Each chosen leaf is checked again under exclusive admission before removal. Recent caches stay even when the target is exceeded. Task state, worktrees, branches, scratch, shared operator caches, orphan caches and legacy caches without complete use evidence remain for explicit inspection and cleanup.

Swarm stays quiet about storage while caches are within the target. During work it prints a short notice, at most once every 10 minutes with the defaults, only when there is something you can act on: caches are over the target, finished tasks are waiting to be cleaned up, or a filesystem is low on free space. The notice gives sizes in GiB and one preview command that works on that host:

```text
Storage: Swarm caches use 45.0 GiB, 5.0 GiB over the 40.0 GiB target. 3 finished tasks can be cleaned up.
  See what can be removed: swarm storage cleanup
```

`swarm node status` always shows current usage against the target and how long ago it was measured, without running an inventory or deleting caches. When part of the inventory could not be measured, the notice says so and the total is a lower bound. Caches that are in use or were used recently can keep usage above the target. Notices go to stderr, including with JSON output, and maintenance failures leave workflow outcomes unchanged. The finished-task count is an estimate; cleanup checks each worktree and branch before removing it.

Use `swarm storage cleanup` to preview cleanup for the current repository, then add `--apply` when ready. Add `--all-repos` to cover every repository registered with `swarm repo add`. Both support `--json`. Removing caches makes later runs download dependencies or rebuild outputs. Reported namespace-byte changes can differ from physical free-space gains because hardlinks, open files and filesystem sharing may retain blocks.

Offline or incomplete repository evidence retains affected caches. Maintenance checks qualifying interrupted Bubblewrap uses even when no space needs reclaiming. Recovery restarts the cache's idle interval, so automatic removal waits for the configured retention period and a later pass. Uses with native or unclassified consumers, incomplete boundary evidence, or live or unreadable process identities stay retained. Leave their pending records intact. Retrying maintenance after its interval is safe; explicit cleanup can also be rerun after interruption. Automatic task and worktree retirement is not enabled.

### Reclaiming managed storage

Use `swarm storage cleanup` to combine merged-task retirement with reclamation of admitted idle cache and scratch leaves. Start with a preview, then apply the scope you reviewed:

```bash
swarm storage cleanup
swarm storage cleanup --apply --json
# Set tracker: local in /path/to/checkout/.swarm/config.yaml for offline tracking.
swarm storage cleanup --root /path/to/checkout
swarm storage cleanup --repo owner/repo --apply
swarm storage cleanup --all-repos --apply --json
```

The preview prints a summary: how many tasks and caches are ready, how many were kept grouped by reason, and the next step. Add `--details` to list every worktree, branch and cache with its outcome.

```text
Storage cleanup preview. Nothing is removed until you run it with --apply.

owner/repo (/path/to/checkout)
  Tasks: 2 of 14 ready to clean up
    5 not checked yet: a preview does not contact the remote; --apply checks them
    4 kept: recorded PR is not merged
    3 kept: no recorded PR submission

Host caches and scratch: 1 of 9 ready to reclaim (about 1.5 GiB)
    8 kept: use evidence missing, incomplete or unresolved

3 items are ready. Run the same command with --apply to clean up; each one is checked again first.
Add --details to list every item and why it was kept.
```

A preview never contacts the remote, so tasks whose remote branch has to be compared show as not checked yet. `--apply` checks them and cleans up the ones that are finished.

The default scope is the current checkout. `--root` selects a checkout and `--repo` selects a registered repository. `--all-repos` uses registered checkouts only and cannot be combined with those selectors. Each repository is authorized independently before apply; a failure is reported while other repositories continue. Fork workers cannot run this command.

Preview is advisory: it reads existing pinned state objects and bounded PR evidence without fetching, creating admission records or changing task authority. Apply reinspects task eligibility through the existing bulk retirement path, including reservations and expected branch heads. A closed issue or expired lease does not establish merge.

For each host resource, apply holds local maintenance exclusion from its fresh retention read through deletion. Local state comes from one coherent read-only snapshot. GitHub state objects are refreshed before the final complete set of object identities is pinned; failed refreshes or changing snapshots retain the resource. A remote claim cannot use this host's storage. Local producers register use of the exact resource, so an admitted use protects it and a new use waits while maintenance removes it.

`eligible` means the preview found sufficient evidence; `removed` records a completed host removal and `absent` means a registered leaf was already missing. Apply first resolves interrupted uses with complete local Bubblewrap boundary evidence and retains newly recovered resources for that pass. Retained resources include active use, interrupted uses without qualifying evidence, and unknown evidence. Legacy, unindexed, orphaned and unresolved resources remain retained. Incomplete state or PR traversal, including inventory limits, is reported with a reason. Byte deltas describe managed namespace observations; hardlinks and filesystem sharing can prevent physical disk savings.

Rerun after an interruption to inspect what remains. Resolve task state and cleanup reservations using the [single-issue recovery workflow](developer.md#after-a-pull-request-is-merged-or-closed), then rerun explicitly. Reports and previews never resolve pending uses or update last-use time. Applied cleanup and writable automatic maintenance recover only uses whose coordinator and exclusively contained Bubblewrap consumers are proven gone. Missing durable use coverage has no automatic upgrade or age-based recovery; keep that storage until its lifecycle can be established. Preserve manifests and authoritative ledgers for recovery and provenance.

### Dependency caches

Sandboxes have no network, so downloaded dependencies must already be on disk. For Go, Rust and Node, SwarmOS does not mount your own `GOMODCACHE`, Cargo `registry` and `git` caches, or npm, pnpm, Yarn and Bun caches, which hold everything you have ever fetched, including private dependencies. Each repository gets its own cache instead, filled on the host before any agent or validation run starts, and mounted read-only in every sandbox.

| Cache | Path under the user cache directory | Filled for | Read by |
| --- | --- | --- | --- |
| Agent | `swarm/agent-deps/<repository key>/<go, rust, python or node>` | Planner, reviewer, developer, tester and resolver runs | Those runs, read-only |
| Validator | `swarm/validate-deps/<repository key>/<go, rust, python or node>` | Validation, including warm-up | Validation checks, read-only |

The prefetch finds every `go.mod`, `go.sum`, `go.work` and `go.work.sum` in the approved base's Git tree, never the candidate worktree, and copies them to the same paths in a temporary directory. It runs `go mod download -json` once in each module directory, then once for each `go.work` in workspace mode, all into the one repository cache. It reads modules from your own module cache first and then from your `GOPROXY`. It runs with a fresh environment: no GitHub token, `SWARM_GITHUB_TOKEN_COMMAND`, SSH agent, Git credential helper or `GOFLAGS`, and with `GOTOOLCHAIN=local`, so it only downloads, verifies and extracts. When a `go.mod` or `go.work` asks for a newer Go than the one installed, the prefetch also downloads that Go release so sandboxed `go` commands can switch to it offline. A `.prefetched-go-<digest>` file records each completed prefetch, so it runs again only when one of those files changes.

For Rust, a root `Cargo.lock` in the approved base enables the cache, and sandboxes see it as a read-only `CARGO_HOME`. The prefetch runs `cargo fetch --locked` on a temporary copy, beside the cache, of the base's `Cargo.lock` and every `Cargo.toml` with an empty `src/lib.rs` stub; no `build.rs`, `.cargo/config.toml` or `rust-toolchain` file is copied, so no build script, rustc wrapper or repository toolchain runs. It runs with a fresh environment: no GitHub token, SSH agent, registry token, `RUSTFLAGS` or rustc wrapper, and rustup does not install toolchains. Your own `~/.cargo/config.toml`, including registry mirrors, does not apply. The prefetch fails if the cache then holds anything besides Cargo's `registry` and `git` downloads and lock files, so no Cargo `config.toml` or `credentials.toml` reaches a sandbox. A `.prefetched-rust-<digest>` file records each completed prefetch, so it runs again only when `Cargo.lock` or a `Cargo.toml` changes.

Unlike build caches, dependency caches never fall back. If the cache directory cannot be prepared safely, or a module cannot be downloaded, `swarm issue work` and `swarm pr work` stop before claiming the task, and validation stops before any check runs. The error names the module, crate or package, for example `prefetch go modules for base 1a2b3c4d5e6f: example.com/missing@v1.0.0: ...`, `prefetch rust modules for base 1a2b3c4d5e6f: dependency missing-crate: ...` or `prefetch node modules for base 1a2b3c4d5e6f: package-lock.json: absent@1.0.0`. For Go, files under any `vendor` or `testdata` directory are ignored, as are symlinks and submodules. A base with more than 128 `go.mod` files, or more than 128 `go.work` files, is an error rather than a partial prefetch.

#### Python

A repository whose approved base has a root `uv.lock` or `requirements*.txt` gets its own Python wheel cache, and sandboxes no longer see your pip, uv or Poetry caches. uv-managed interpreters stay mounted. The prefetch never builds a package and never runs package code:

- For `uv.lock`, it runs `uv export --frozen --offline --no-build --no-config` on a temporary copy of the base's `uv.lock` and `pyproject.toml`, which only reads the lockfile.
- For the export and each `requirements*.txt`, it runs `python3 -I -m pip download --only-binary=:all:` into the cache. pip downloads wheels only, so an sdist's `setup.py` or build backend never runs. The export is downloaded with `--no-deps --require-hashes`.

Before pip runs, every requirements file must contain only registry requirements (a name, extras, version specifiers and markers), `--hash` options, and `-r` or `-c` references to another root `requirements*.txt`. Editable installs, paths, URLs, VCS and `name @ url` references, `${VAR}` expansion and every other option, such as `--no-binary` or `--index-url`, are rejected with the file and line. The prefetch environment has no GitHub token, SSH agent, Git credential helper, pip or uv configuration file, or `PYTHONPATH`; it copies only `PATH`, `PIP_INDEX_URL`, `PIP_EXTRA_INDEX_URL`, `PIP_TRUSTED_HOST`, `PIP_CERT` and `SSL_CERT_FILE`.

A dependency that publishes only an sdist is reported, not built, and the run stops before it claims work, for example `prefetch python modules for base 1a2b3c4d5e6f: requirements.txt: missing==2.0: no compatible wheel (sdist-only dependencies are not built)`. Wheels are chosen for the host's `python3`.

Sandboxes find the wheels through `PIP_FIND_LINKS`, so `pip install --no-index -r requirements.txt` works offline. With uv, run `uv pip install --offline --find-links "$PIP_FIND_LINKS" -r requirements.txt`. A Python repository with neither file, for example a Poetry project, keeps read-only access to your host pip, uv and Poetry caches.

#### Node

For Node, commit a supported lockfile at the repository root. If the checkout
has competing locks, declare the intended manager and exact version in
`package.json` using `packageManager`. SwarmOS prepares the matching lock
in a temporary copy with the approved package manifests and any pnpm workspace
declaration. npm uses `npm-shrinkwrap.json` when both npm lockfiles are present.

| Lockfile | Command | Sandbox variable |
| --- | --- | --- |
| `package-lock.json` or `npm-shrinkwrap.json` | `npm ci --ignore-scripts --no-audit --no-fund` | `npm_config_cache` = `<cache>/npm` |
| `pnpm-lock.yaml` | `pnpm fetch --frozen-lockfile` | `npm_config_store_dir` = `<cache>/pnpm-store` |
| `yarn.lock` (Yarn 1) | `yarn install --frozen-lockfile --ignore-scripts --non-interactive` | `YARN_CACHE_FOLDER` = `<cache>/yarn` |
| `yarn.lock` (Yarn 2 and later) | `yarn install --immutable --mode=skip-build` | `YARN_CACHE_FOLDER` = `<cache>/yarn` |

No package lifecycle script, `binding.gyp` build or `.pnpmfile.cjs` hook runs. The environment is fresh, as for Go: it carries `PATH`, your `npm_config_registry` or `YARN_NPM_REGISTRY_SERVER` if set, empty user and global npmrc files, and switches that turn scripts and corepack downloads off. No GitHub token, npm token, SSH agent or `NODE_OPTIONS` reaches it. The repository's `.npmrc`, `.yarnrc*`, `.yarn/` and `.pnpmfile.cjs` are never copied, and the `packageManager` field is dropped, so a repository cannot change the registry or run its own package manager build. A `.prefetched-node-<digest>` file records each completed prefetch, so it runs again only when a lockfile or `package.json` changes.

Node has these limits:

- Git-hosted dependencies (`git+`, `github:`, codeload tarballs and Yarn `#commit=`) are refused before anything runs, because fetching them runs their `prepare` script. The error names each one.
- Private registries that need credentials are not supported, because no npmrc or token reaches the prefetch.
- Install the selected npm, pnpm or Yarn release on the preparation host and make it visible in the selected isolated environment. Use the lockfile format for that release. Independent nested locks need a root workspace lock or an operator-provisioned offline environment.
- Playwright and Cypress browser downloads are not lockfile packages, so their host caches stay mounted read-only (`node-browsers` below).

Other ecosystems have no fetch-only download command yet, so they keep read-only access to your host caches, as before:

| Ecosystem | Host caches still mounted read-only | Why |
| --- | --- | --- |
| Node browsers (`node-browsers`) | Playwright, Cypress | Browser binaries, not lockfile packages |
| .NET | NuGet packages | Restore runs MSBuild |
| Maven | `~/.m2/repository` | Plugins run during resolve |
| Gradle | `~/.gradle/caches`, `~/.gradle/wrapper` | Build scripts run during resolve |
| C/C++ | vcpkg binary cache | vcpkg ports run build scripts |

`swarm repo doctor` shows a `dependency-caches` check that lists each ecosystem's mode and names those sharing host caches. `swarm node status` shows the same, and `swarm node status --json` reports it as `dependency_caches`.

To mount your host-wide Go module cache, Cargo caches, Python caches and Node package caches read-only again on one machine, set `share_host_dependency_caches: true` in the node profile (`~/.config/swarm/node.yaml`, or the file named by `SWARM_NODE_CONFIG`). This is off by default, it is a node setting only, and `.swarm/config.yaml` rejects it. Doctor reports the opt-in as a `WARN`. Validation in CI always uses per-repository caches.

#### Private Go modules

A module that your `GOPRIVATE` or `GONOPROXY` marks private is never copied from your own module cache and never fetched with credentials, so by default a repository that requires one stops with an error naming the module and the `private_go_modules` node setting. To let one repository's prefetch fetch them, register the repository (`swarm repo add`) and list its private module patterns in the node profile:

```yaml
private_go_modules:
  acme/payments:
    - github.com/acme/*
```

Keys are registered repositories in `owner/repo` form; issue and PR worktrees resolve to the repository they belong to. Patterns use `GOPRIVATE` syntax, one per entry, and must start with a literal host name such as `github.com`, so `*` and `*.corp.example.com` are rejected. An entry with an invalid repository or pattern allows nothing. Like `share_host_dependency_caches`, this is a node setting only, and `.swarm/config.yaml` rejects it.

With the allowance, the prefetch first runs `go mod download` for only the allowed modules the approved base lists, on the host, with your own `HOME`, Git configuration, SSH agent, `NETRC` and `GOAUTH`, and `GOPROXY=direct`. SwarmOS and GitHub tokens are never passed. The modules land only in that repository's cache; another repository requiring the same module still fails unless it has its own entry. The usual credential-free download then runs with the allowed patterns added to `GOPRIVATE`, `GONOPROXY` and `GONOSUMDB`, so private paths are never sent to a proxy or checksum database. Agents and validation checks only see the read-only cache, never the credentials.

Removing an entry stops the next prefetch for that repository, even with a filled cache, but modules already fetched stay in that repository's cache until you delete it. Private patterns set only with `go env -w` are not seen by the preflight; such a module still fails to download, with a hint to add the setting. CI has no node profile, so validation in CI cannot prefetch private modules. `swarm node status` lists every entry and whether its repository is registered (`private_go_modules` in `--json`), and `swarm repo doctor` shows the patterns allowed for the current repository, with a `WARN` for an invalid entry or an unregistered repository.

**Adding an ecosystem:** add an entry to `dependencyEcosystems` in `internal/sandbox/dependency_cache.go`. An adapter needs a `Prefetch` that runs only a fetch-only command; anything that can run package code stays `NoPrefetch`. Every `addCache` call in `internal/sandbox/toolchain.go` names its ecosystem, and `TestEveryMountedEcosystemIsClassified` fails until the ecosystem is in the table.

Released builds can reuse a coordinator-recorded passing validation at `swarm issue submit` or `swarm pr submit` when the checkpoint tree, approved base, policy digest, worker, claim, and swarm version still match. Submit shows the original run's age and short tree SHA in its output and PR evidence. Explicit validation, CI, development builds, and fork submissions continue to run checks.

---

## 4. Plan Review Gates (`none | agent | human`)

- **`none`**: Runs the planner to generate `PLAN.md` and `TEST_PLAN.md`, then proceeds directly to implementation and validation.
- **`agent`**: Runs your configured reviewer agent inside an isolated read-only snapshot. Implementation starts only when `.swarm/active/REVIEW.md` begins with `VERDICT: APPROVED` (bound to the current WorkUnit, plan, and test-plan digests).
- **`human`**: Pauses after publishing the plan so a maintainer can inspect the design and run `swarm issue review-plan <issue> --approve` or `swarm issue review-plan <issue> --reject`.

A CLI `--gate` flag can always make review stricter (for example, upgrading `none` to `agent` or `human`), while preserving the minimum gate required by the issue and repository policy.

`swarm issue approve <issue>` authorizes the issue's WorkUnit contract for execution; `swarm issue review-plan <issue> --approve` separately approves the implementation plan before code changes. `swarm issue submit <issue>` links a Draft PR proposing the implementation. Continue development with `swarm pr work <PR>` or update ancestry with `swarm pr rebase <PR>`, then validate and publish with `swarm pr submit <PR>`. A changed target baseline requires approval of its policy; PR revisions do not bypass human plan gates. Review code and acceptance criteria in GitHub before merging.

---

## Related Guides

- **[Day in the Life of a Repo Admin (`docs/ADMIN_GUIDE.md`)](ADMIN_GUIDE.md)** — Daily maintainer playbook for `swarm repo plan`, triage labels, and Draft PR provenance review.
- **[GitHub Security, Branching & Agent Authorization (`docs/GITHUB.md`)](GITHUB.md)** — Configure repository rulesets, `SWARM_GITHUB_TOKEN`, and role-separated collaborator accounts.
- **[Developer & Worker Guide (`docs/developer.md`)](developer.md)** — Everyday CLI workflows, interactive `swarm issue stage`, agent harness table, reviewer isolation, checkpoints, and recovery.
- **[Working with Grok Bot (`docs/grokbot.md`)](grokbot.md)** — Connect Grok Bot to GitHub and coordinate SwarmOS tasks.
- **[Working with OpenAI Dot & Codex (`docs/openai-dot.md`)](openai-dot.md)** — Configure Codex Cloud environments and remote repositories for OpenAI Dots.
- **[Workflows & Review Gates (`docs/WORKFLOWS.md`)](WORKFLOWS.md)** — Role prompts, artifacts, and gate transitions.
- **[Architecture (`docs/ARCHITECTURE.md`)](ARCHITECTURE.md)** — Git-CAS coordination, fencing, and worktree lifecycle.

### Project readiness

On a fresh Linux worker, start by checking the tools and offline packages
visible to the selected developer and tester.

1. Run `swarm repo doctor` to inspect the current checkout and any stores
   already on the worker. Install the required tool versions and provision
   operator-managed stores reported by doctor.
2. Run `swarm issue work <number> --dry-run` to see the approved commit,
   detected projects, selected role environments, and checks awaiting execution.
3. Run `swarm issue work <number>`. For native Codex and Bubblewrap-backed
   OpenCode, SwarmOS prepares supported lockfiles on the host and checks the
   resulting read-only stores inside the selected worker environments.
   Required checks that fail or remain unverified block the affected work.

For a Node project, check the Node version, the selected package manager and
the locked packages in that order. For example, if `package.json` specifies
`engines.node: ">=24"`, make Node 24 or a compatible newer version visible
in the worker. If npm is missing, install the release required by
`packageManager`. If a locked package is missing, make the package available
to the preparation host or include it in the offline image.

For Python, provide a compatible interpreter and binary wheels for supported
`requirements*.txt` or `uv.lock` inputs. For C and C++, put declared headers
and libraries on the isolated compiler and linker search paths. For .NET,
provide the SDK, reference packs and local NuGet packages.

For Maven, provide Java, Maven and the literal JAR dependencies and their POMs
in the local repository. For Gradle, supply Java and Gradle, match any
declared wrapper distribution version, and provision the locked JARs in
the local Gradle cache. These checks cover supported static declarations and artifact presence.
Java projects that rely on build scripts, plugins or inherited dependencies
may need a setup step beyond the static checks.

To supply tools and dependencies together, provision a local OCI image and set
`execution.backend: oci`, `execution.container_runtime` to `docker` or
`podman`, and `execution.container_image` to the image's digest-pinned
reference. Set `authentication: none` on each selected offline agent entry.
Include the tools and stores in the selected image. Set `PIP_FIND_LINKS` to
the in-image wheel directory for Python. If Java stores are outside the
worker's standard locations, set `SWARM_MAVEN_REPOSITORY` to the in-image
Maven repository or `SWARM_GRADLE_CACHES` to the in-image Gradle cache
directory.

### Task-local browser previews

Enable browser checks when agents need to verify a page's rendered output. Add this to the repository policy before approving work:

```yaml
execution:
  mode: isolated
  backend: native
  browser_profile: true
```

The profile supports Linux hosts with Bubblewrap, a systemd 254+ user manager and a mounted cgroup v2 memory controller. While the profile is enabled, every tool command runs in a verified user scope with a fixed 2 GiB memory limit and no swap. Doctor and work preflight check the scope and launch the cached browser before claiming work. Provision Chromium and its system libraries on the host:

```bash
npx playwright install --with-deps chromium
swarm repo doctor
```

SwarmOS discovers the Playwright cache through `PLAYWRIGHT_BROWSERS_PATH` or the usual `ms-playwright` cache directory and mounts it read-only through the existing `node-browsers` dependency support. It never downloads browsers inside a tool command. Changing candidate policy files cannot enable the profile; task execution uses the approved base.

Keep the preview server and browser in one `swarm_shell` command or one required check: their private loopback lasts only for that command, with a two-minute limit. For example, this shell script writes a rendered page and screenshot to `browser-output`:

```bash
set -eu
mkdir -p browser-output
printf '<p>Hello from the preview</p>' > browser-output/index.html
python3 -m http.server 8765 --bind 127.0.0.1 --directory browser-output > browser-output/server.log 2>&1 &
server=$!
trap 'kill "$server" 2>/dev/null || :; wait "$server" 2>/dev/null || :' EXIT
state=$(mktemp -d)
for browser in "$PLAYWRIGHT_BROWSERS_PATH"/chromium_headless_shell-*/chrome-headless-shell-*/chrome-headless-shell; do
    test -x "$browser" && break
done
python3 - <<'READY'
import time, urllib.request
for attempt in range(100):
    try:
        urllib.request.urlopen("http://127.0.0.1:8765/", timeout=.2).close()
        break
    except OSError:
        time.sleep(.05)
else:
    raise SystemExit("preview server did not become ready")
READY
"$browser" --no-sandbox --headless --disable-gpu --user-data-dir="$state/dom" --dump-dom http://127.0.0.1:8765/ > browser-output/dom.html 2> browser-output/dom.log
"$browser" --no-sandbox --headless --disable-gpu --user-data-dir="$state/png" --screenshot="$PWD/browser-output/preview.png" http://127.0.0.1:8765/ > browser-output/screenshot.log 2>&1
test -s browser-output/preview.png
grep -q 'Hello from the preview' browser-output/dom.html
rm -rf "$state"
```

Chromium uses `--no-sandbox` because Bubblewrap supplies the filesystem, credential and network boundary. Browser state stays in fresh task-local directories; host desktop sockets and browser profiles are outside the boundary. Host loopback, LAN and external networks remain inaccessible. Codex agents use this profile through native required-check validation; their own shell sandbox is unchanged. The repository's [preview fixture](../internal/sandbox/testdata/browser-preview.sh) also verifies JavaScript-rendered DOM and the PNG signature.
