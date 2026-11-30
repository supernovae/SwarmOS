# Day in the Life of a SwarmOS Repository Admin

Configure `tracker` in `.swarm/config.yaml`; it defaults to `github`. Set it to `local` for offline tracking.

This guide walks through how a repository maintainer, tech lead, or engineering manager uses SwarmOS day-to-day to stay **ahead of Pull Requests**—turning roadmaps and raw issue backlogs into dependency-ordered `WorkUnit` contracts, governing how plans are produced and reviewed, and auditing provenance-attested Draft PRs.

```mermaid
flowchart LR
    Morning["🌅 1. Morning<br/>Define Goals & Decompose<br/>swarm repo plan --from / --scan"] --> Midday["☀️ 2. Mid-Day<br/>Approve & Govern Gates<br/>swarm issue approve / issue review-plan"]
    Midday --> Afternoon["🌇 3. Afternoon<br/>Audit Provenance & Merge<br/>Living Comment & Draft PR"]
```

Optional for organization repositories: use `swarm issue parent create --epic --title "Roadmap" --body-file ROADMAP.md` or `swarm repo plan --from ROADMAP.md --apply --epic` to request the Epic issue type. `swarm issue epic create` remains a compatibility alias for typed creation.

---

## 1. One-Time Setup: Define Your Repository's Goals, Skills & Issue Forms

When you initialize a repository (or upgrade an existing `.swarm/` setup), SwarmOS scaffolds local agent factory contracts, preset GitHub Issue Forms (including `.github/ISSUE_TEMPLATE/swarm-community.yml` for community intake and `swarm-workunit.yml` for draft WorkUnits), and syncs `swarm:*` repository labels:

```bash
swarm repo init --sync-labels
swarm repo doctor
```

In a Go repository, the generated `.swarm/validation/required-checks.yaml` includes a gofmt `fmt` check next to `build`, `test`, and `go vet`. If your CI runs other lint or format tools, such as staticcheck or golangci-lint, `swarm repo doctor` warns about each one that no required check covers and suggests an entry. Add the ones you want to the policy on your default branch so agents catch those findings before CI does. See [validation policy](project.md#validation-policy-and-protected-paths).

SwarmOS itself uses a repository-specific required policy to catch regressions before merge. Alongside formatting, build, vet, and staticcheck, its required test checks cover:

- The full non-race `internal/cli` package split across CI shards (`cli-regressions-a` and `cli-regressions-b`), plus the named CLI smoke/security subset (`cli-smoke-security`) during local task loops.
- The full `internal/validation`, `internal/harness`, `internal/coordination`, `internal/lease`, and `internal/contract` package trees (`core-regressions`).
- The full `internal/gitcredential` and `internal/safefs` package trees (`filesystem-security`), and `cmd/changelog` and `internal/changelog` (`changelog-regressions`).
- Named security subsets in `internal/agent`, `internal/sandbox`, and `internal/fork`.

See the [required policy](../.swarm/validation/required-checks.yaml) for the exact commands and test selections. `make test` runs the ordinary full repository suite. Full repository race coverage runs through `make check` locally and the scheduled/release full-validation workflow; it is not part of the required PR policy. Policy updates take effect for subsequent PRs after merging because validation uses the PR's trusted base policy.

### Onboarding an existing repository

A repository with years of history, its own CI, and an established `AGENTS.md` deserves a gentler start than a fresh scaffold. Two tools help:

- **Preview first.** `swarm repo init --dry-run --verbose` lists every file init would create, update, or keep, with diffs for files that already exist, and writes nothing. Add `--json` for a machine-readable report.
- **Carry custom role prompts forward.** With your prompt edits committed, run `swarm repo init --merge-prompts --dry-run` to compare the proposal with both your committed prompt and its prior managed template. Run `swarm repo init --merge-prompts` to apply clean proposals. An overlap, an unavailable prior template, or pending changes to a managed path call for a manual decision before apply. Review and commit the prompt and manifest diff, then run `swarm repo doctor` to check whether WorkUnits pinned to earlier guidance need a refresh.
- **Onboard with your coding agent.** `swarm repo onboard` prints a guide any harness can follow, so it works before SwarmOS has written a single file:

  ```bash
  codex "$(swarm repo onboard)"
  ```

  The agent surveys your build and CI, proposes `.swarm/validation/required-checks.yaml` entries that match what CI really runs, runs `swarm repo init`, fills in `.swarm/project.md` and friends, merges SwarmOS files with anything you already had, runs each check once, and shows you the diff. It asks before writing and leaves committing to you.

After the first run, Claude Code and OpenCode also have the guide as `/swarm-onboard`. Use it again after upgrading `swarm` to merge any files you've customized.

> [!NOTE]
> **GitHub Organization & Repository Checklist:**
> 1. **Use Parent Issues**: SwarmOS uses `swarm:parent` issues with native sub-issues on personal and organization repositories. No issue type setup is needed.
> 2. **Check Repository Setup**: Run `swarm repo doctor`. Publishing parent hierarchies requires repository `maintain` or `admin` permission.
> 3. **Review Issue Forms & Intake Settings**: `swarm repo init` creates local `.github/ISSUE_TEMPLATE/` forms and syncs `swarm:*` labels, while GitHub's own web UI and API issue creation remain governed by your GitHub repository and organization settings. Review your repository's issue forms (`swarm-community.yml` vs `swarm-workunit.yml`) and organization issue-type permissions in GitHub Settings.
As a repo admin, tailor three foundational files before your team or community starts swarming:

1. **`.swarm/goals.md`** — Your project's mission, quality bar, architectural priorities, and non-negotiable safety invariants. SwarmOS compiles this file into every agent's `.swarm/active/SYSTEM_PROMPT.md` and uses it during `swarm repo plan --scan` to check backlog alignment.
2. **`.swarm/rules/*.md` & `.swarm/skills/*.md`** — Reusable engineering rules and triage/planning skills. If your organization shares standard templates across repositories, pass `--template-dir /path/to/org-templates` during `swarm repo init`. `.swarm/rules/lessons.md` holds what contributors have learned about the repo the hard way. Agents note their own surprises as they work, and `swarm repo lessons --apply` collects those from merged PRs for you to review and commit (see [Let the repo remember what it learned](backlog.md#6-let-the-repo-remember-what-it-learned)). Every agent reads the file with every task.
3. **`.swarm/config.yaml` (`plan_mode` & `default_gate`)** — Control how plans are created and reviewed:
   - `plan_mode: auto` (default) — Allows automated planner agents (`swarm issue work` or `swarm pr work`) and interactive staging (`swarm issue stage --phase plan` or `swarm pr stage <PR> --phase plan`).
   - `plan_mode: agent` — Requires plans to be generated by a configured planner agent in `.swarm/config.yaml` (disallows manual `issue stage` and `pr stage --phase plan`).
   - `plan_mode: interactive` — Pauses `swarm issue work` or `swarm pr work` at `awaiting-plan` after provisioning the respective worktree so a developer or interactive harness writes `PLAN.md` and `TEST_PLAN.md` and runs `swarm issue stage <N> --phase plan` or `swarm pr stage <PR> --phase plan` in the appropriate worktree.
   - `default_gate: none | agent | human` — Sets the minimum review a plan needs before implementation. A WorkUnit or workflow can ask for a stricter gate, but never a weaker one.
   - `security.reviewer_collaborators`, `security.reviewer_agents`, and `security.independent_review` — Name who can approve plans. Reviewers listed in `reviewer_collaborators` are assigned and mentioned when a plan pauses at a human gate. See [Name your reviewers](GITHUB.md#name-your-reviewers).

Set `lease.plan_replan_limit` to control automatic planner retries after an agent rejects a plan. Omit it for two extra attempts, set it to `0` to require manual recovery after the initial rejection, or choose another nonnegative integer. The limit comes from each task's approved baseline; changing the checkout's config does not change a running task's budget. Node workers skip tasks that exhaust it. See [Recovering from a rejected agent plan](WORKFLOWS.md#recovering-from-a-rejected-agent-plan) for staging, human review, and fork reset behavior.

Commit your `.swarm/` and `.github/` changes to `main` so they become the immutable baseline for all tasks.

---

## 2. Morning: Turn Roadmaps & Raw Issues into Execution Waves (`swarm repo plan`)

Instead of waiting for uncoordinated PRs to land in your review queue, start the day by shaping the backlog with `swarm repo plan` (using `/swarm-project-plan` in Claude Code / OpenCode, or the shared `.swarm/skills/triage-and-plan.md` skill as a regular prompt in Codex / `omp`).

### Option A: Turn an Idea into a Roadmap File, Parent Issue & Child WorkUnits (`--from`)

Write a repo-local Markdown roadmap (`ROADMAP.md`) with a top-level `# <Roadmap Title>` and one `## <Task Title>` section per child task (each with `### Objective`, `### Constraints`, observable `### Acceptance Criteria` checkboxes, and optional `depends on: <earlier-step-number>`), then preview and publish the hierarchy. To include expected file changes, add a `### Expected Writes` section with one `- path` bullet per file or directory. In YAML roadmaps, use the `expected_writes` list.

```bash
# 1. Preview the Parent and Step 1..N child tasks and execution waves (no tracker changes)
swarm repo plan --from ROADMAP.md

# 2. Maintainer-only: publish one parent issue labelled `swarm:parent` containing the full plan
#    and attach draft child WorkUnit sub-issues (swarm:draft)
swarm repo plan --from ROADMAP.md --apply

# 3. Selectively approve the child WorkUnit issues you want workers to claim first
swarm issue approve 2
```

Publishing also mirrors child dependencies as native blocked-by links and sets sub-issue order to match the roadmap. Projection failures produce warnings while preserving created issues and their WorkUnits; hierarchy-link failures still stop publication. Reapplying retries these projections for reused children.

Re-running `swarm repo plan --from ROADMAP.md --apply` is idempotent: it reuses the existing parent issue and unchanged child issues, refreshes the parent body if you added new tasks, creates and links only the new child tasks as `swarm:draft`, and reports any removed tasks as leftovers without closing them. You can also create a standalone parent issue and attach child WorkUnits directly:

```bash
swarm issue parent create --title "Q4 Reliability Roadmap" --body-file EPIC.md
swarm issue create --parent 10 --title "Add circuit breaker" \
  --objective "Prevent cascading retries" \
  --constraint "No new external dependencies" \
  --write-path internal/api/circuit_breaker.go \
  --acceptance "Unit tests cover open/half-open transitions"
```
#### Apply a reviewed revision to a draft child

Keep the task’s stable `id` and publish the revised roadmap to the upstream default branch. Preview the full commit object ID to review the current issue text, contract changes, and any new siblings.

```bash
swarm repo plan --from ROADMAP.md --revision "$commit"
swarm repo plan --from ROADMAP.md --revision "$commit" --apply --expect-preview "$preview_digest"
```

Use the digest printed by the preview. Each apply can revise one existing draft and add siblings. Apply preserves the existing issue number, title, and body, and updates the roadmap’s managed dependency links. Run `swarm issue approve <issue-number>` when the revised draft is ready for work. Approval and execution use the committed roadmap definition.

If a publication is interrupted, rerun the apply with the same commit and preview digest. If a draft changed after publication started, run the preview again with the same `--from` and `--revision`. Review the current issue text and the proposed Git contract, then rerun with `--apply --expect-preview` and the new digest to finish the recorded publication. If the command reports an edit before publication started, retry the recorded apply to cancel its reservation, then preview the current draft. If a create response was lost, verify the matching draft on the tracker before retrying.

### Option B: Scan, Import & Triage Open GitHub Issues (`--scan`)

When users or teammates open raw, unstructured issues on GitHub, run `swarm repo plan --scan` to sense-make the open backlog against `.swarm/goals.md`, `.swarm/rules/`, and your codebase:

```bash
# Preview the backlog sense-making report in your terminal
swarm repo plan --scan

# Apply triage labels, normalize unstructured issues into valid WorkUnits,
# and post the sense-making report to tracking issue #1
swarm repo plan --scan --apply --normalize --publish-issue 1
```

Use `swarm repo plan --scan` to review parent completion and decide what to work on next.

- **Summarizes linked children for open parents** so you can review parents whose children all have verified merges and spot those that need an owner decision. The report links to available issue and pull request evidence and flags incomplete reads. Local scans use recorded pull request outcomes. Parents stay outside worker selection and execution waves.
- **Classifies open issues (including `swarm:community` intake reports) with a triage label**:
  - `swarm:ready` — Valid, maintainer-approved `WorkUnit` ready for agents to claim.
  - `swarm:draft` — Valid structured `WorkUnit` awaiting your `swarm issue approve <N>`.
  - `swarm:needs-scope` — Raw or `swarm:community` intake issue missing structured `Objective`, `Constraints`, or `Acceptance Criteria`. Passing `--normalize` with `--apply` converts the issue body into a structured `WorkUnit` draft (`swarm:draft`) for maintainer review.
  - `swarm:blocked` — Issue waiting on verified completion of `depends_on` prerequisites or touching `protected_paths` (`.github/workflows/**`, `.swarm/**`) without `allow_harness_changes: true`.
  - If issues `#12` and `#15` both declare `internal/api/handler.go` under **Expected Writes**, `swarm repo plan --scan` flags the overlap and places them in separate execution waves. A shared reference in the objective leaves the comparison to the declarations. Issues without a declaration appear as unknown.
- **Sorts open pull requests into lanes too** (competing, dependency updates, quiet, ready for review, in progress), noting which belong to a WorkUnit. See [Dependency updates without the noise](backlog.md#5-dependency-updates-without-the-noise) for taming Dependabot.
- **Sorts the backlog into lanes** (stabilize first, probable duplicates, quiet for a while, ask the author, waiting, ready, needs a decision) so a large backlog reads as a short to-do list. See [Owning a Busy Repository](backlog.md) for the full walkthrough and `--stale-days`.
- **Suggests dimensions for each issue** so you can see its size, uncertainty, and risk at a glance. See [Matching the plan to the work](WORKFLOWS.md#matching-the-plan-to-the-work). Raw issues with `uncertainty=unknown` get a suggested `human` plan gate in their normalized draft; `risk=urgent` takes precedence and suggests at least an `agent` gate. Maintainers review these drafts before approval.

---

## 3. Mid-Day: Approve Tasks & Monitor Living Issue Projections

### Approving Vetted Drafts
Once you are happy with the scope of the issues in **Wave 1**, approve them for execution:

```bash
swarm issue approve 12
swarm issue approve 14
```

`swarm issue approve` removes `swarm:draft` / `swarm:needs-scope` / `swarm:blocked`, applies `swarm:ready`, and records the cryptographic `task_digest`, `policy_digest`, and `base_sha` in `refs/heads/swarm-state/issue-<N>`. This approves the issue's WorkUnit contract for execution, not the plan or completed code.

Before approving, `swarm issue approve` prints the same suggested dimensions, signals, and hints as `swarm issue lint`. With `--json`, the advice goes to stderr and the approval document gains `suggested_dimensions`, `signals`, and `hints` fields. The advice never blocks approval. A hint such as "consider `swarm issue decompose`" is a good moment to split the issue before a worker spends a long claim on it.

### When a Planner Recommends a Split

The planner sizes each WorkUnit against the approved total claim budget, `lease.duration × (1 + lease.max_renewals)`. If one plan, implement, and validate cycle cannot fit, the planner writes the line `Split recommendation: required` in `PLAN.md`, followed by proposed child WorkUnits, each with an objective and acceptance criteria. `swarm issue work`, `swarm pr work`, and `swarm node run` then stop after planning, skip review and implementation, and print `swarm issue decompose <issue>` for the linked issue.

Preview the planner's versioned child graph from the latest recorded design artifact:

```bash
swarm issue decompose 12 --dry-run
swarm issue decompose 12
swarm issue status 12
```

The preview includes symbolic dependencies, dimensions, execution profiles, inherited harness permission and uncovered parent acceptance criteria. A worktree `PLAN.md` is not the source. Malformed recommendations create nothing; when no recommendation exists, decomposition uses the WorkUnit's subtasks or acceptance criteria. Review gaps before using `--accept-uncovered` to record an explicit override. Omit `--sequential` for a proposal: its declared graph determines the order.

Children start as `swarm:draft` and need their own `swarm issue approve` and plan gate. They inherit constraints, workflow, gate, required capabilities, harness permission and risk. Size and uncertainty are assessed for the child, rather than copied from the parent. On GitHub, native sub-issue order and blocked-by links mirror the graph.

A successful decomposition records the graph, releases the parent's claim and marks it `swarm:decomposed`. Its artifacts, checkpoints and worktree files remain available. Work selection skips the retired parent even if someone edits its labels. Retry the command after a linking or label failure to reuse recorded children. An ambiguous issue-create response blocks the reservation for operator recovery.

Approve and work children in dependency order, using `swarm issue status 12` for progress. Once they merge, `swarm issue reconcile 12` closes the parent as completed; reconciling a recorded child also attempts the rollup. A closed or superseded child without verified merge evidence remains a blocker. API failures warn and leave the parent open. These commands also work with the local backend.

### Following Progress in the Single Living Issue Comment
As workers claim tasks and move through `plan` $\rightarrow$ `review` $\rightarrow$ `implement` $\rightarrow$ `validate`, SwarmOS updates a **single living comment** (`### 🐝 SwarmOS Orchestration & Provenance State`) on each GitHub Issue rather than spamming new comments on every heartbeat:

- **Status Summary Table**: Current phase, lease status, effective gate, base SHA, checkpoint SHA, task/policy digests, and linked Draft PR.
- **Harness & Model Provenance Table**: Shows the exact role (`planner`, `reviewer`, `developer`, `tester`), configured agent, harness driver (`claude`, `codex`, `opencode`, `omp`), CLI version, model selector, sandbox boundary (`host`, `sandbox-exec`, `bwrap`, `container`), and artifact SHA-256 digest.
- **Collapsible `<details>` Artifacts**: Click to expand the full `PLAN.md`, `TEST_PLAN.md`, `REVIEW.md` verdict, implementation diff summary, and validation check logs directly inside the issue thread.

### Capping and Revoking Claims
Every claim and renewal lasts at most the `lease.duration` in the task's approved baseline, whether the worker is a same-repository collaborator or a fork contributor. `swarm issue work` and `swarm node run` use the approved duration. `swarm issue claim --duration` and `swarm issue renew --duration` can ask for less time, but a longer request is clamped to the approved duration. Editing the checkout's `.swarm/config.yaml` does not raise it. `lease.max_renewals` and the total claim budget work as before.

If a claim is abandoned or held without progress, a maintainer with `approve-task` permission can end it:

```bash
swarm issue revoke 12 --reason "No progress since Monday; returning to the queue"
```

Revoke works on the github backend for same-repository and fork-coordinated claims. It records your login, the reason, and the time in `refs/heads/swarm-state/issue-<N>`, posts an audit comment naming you and the reason, and removes the `swarm:claimed` and `swarm:in-progress` labels. For a fork claim, the same atomic push removes the claim from the contributor's `refs/heads/swarm-contributors/<login>` index, so it no longer counts toward `fork.max_active_claims`.

Revoke only ends the claim. It does not approve, edit, or publish anything. The task approval, artifacts, and checkpoints stay in place, and the issue can be claimed again right away. The next same-repository claimer resumes from a retained same-repository checkpoint. A fork contributor's checkpoint branch stays in their fork, but as with any takeover of fork work, the next claim starts from the approved base. The previous holder's next heartbeat, checkpoint, artifact, stage, or submit fails with a claim-fence error. If the claim changes while you revoke (for example, a new worker claims it), the command fails without touching the new claim; check `swarm issue status <N>` and retry if needed. Revoke is refused when the issue has no active claim, when you lack `approve-task` permission, and in `--fork` contributor mode.

### Reviewing Human-Gated Plans (`--gate human`)
For sensitive architectural tasks where you set `gate: human`:
1. The worker generates `PLAN.md` and `TEST_PLAN.md` and pauses with label `swarm:plan-review`.
2. Expand the `📋 Implementation Plan` and `🧪 Test Plan` blocks in the living issue comment.
3. Approve or request changes from your terminal:
   ```bash
   swarm issue review-plan 12 --approve --notes "Approved — keep the retry backoff capped at 30s"
   ```

`swarm issue review-plan` records the separate implementation-plan approval; code and acceptance review happen later on the linked PR in GitHub.

---

## 4. Afternoon: Audit Provenance & Merge Draft PRs

When a worker runs `swarm issue submit <N>`, SwarmOS opens (or reuses) a linked Draft Pull Request proposing implementation of the approved issue contract. `swarm issue status <N>` shows its PR number and URL. The PR gives reviewers everything needed to assess the implementation:

1. **Contract Checklist**: `Closes #<N>`, `## Objective`, `## Constraints`, and `## Acceptance criteria`.
2. **`## 🔒 Harness & Model Provenance Attestation`**:
   - A human-readable table of every role's harness, CLI version, model, execution boundary, and artifact SHA-256 digest.
   - A collapsible `Machine-Readable Provenance Attestation (JSON)` block containing the schema-versioned `ProvenanceAttestation` payload with **zero PII** (no local usernames, hostnames, filesystem paths, or environment secrets).
3. **`## 📦 Attached SwarmOS Artifacts`**:
   - Collapsible `<details>` sections containing the exact `PLAN.md`, `TEST_PLAN.md`, `REVIEW.md` audit, implementation diff stat, and baseline-pinned validation check results.
4. **Independent CI Verification**:
   - The consumer `.github/workflows/swarm-validate.yml` runs `swarm repo validate --base "$BASE_SHA"` in GitHub Actions to confirm all required checks pass and no protected paths were modified without requiring an issue claim. For pull requests that maintainers open from branches in the repository, it lists protected-path changes in the job summary instead of failing, so policy edits stay visible without blocking the people allowed to make them.

5. **Hosted Review Bots (optional)**:
   - If your organization uses Codex code review, Copilot code review, or Cursor Bugbot, they can review the Draft PR like any other. `swarm pr status <PR>` lists their checks and reviews and says whether each one covers the current head. See [Working Alongside Hosted Agents & Review Bots](GITHUB.md#4-working-alongside-hosted-agents--review-bots).

Final code and acceptance review happen in GitHub. For another implementation pass, use `swarm pr work <PR>`; use `swarm pr rebase <PR>` to update ancestry, and `swarm pr submit <PR>` to publish the validated revision to the same PR. A newer target policy requires maintainer approval of the linked issue's baseline. See [Continuing an Existing PR](developer.md#continuing-an-existing-pr).

Once SwarmOS verifies the merge of a Wave 1 issue’s recorded submission, that prerequisite is satisfied for Wave 2 workers running `swarm issue claim --next` or `swarm issue work --next`. GitHub’s **Completed** closure also satisfies a prerequisite when the ledger confirms there is no recorded submission. Use it for finished work such as research that did not need a PR. The local tracker follows the same rule. A recorded submission requires a verified merge, and work without a recorded submission requires an explicit completed closure. An ordinary closure, local draft PR, or branch merge alone leaves the dependency blocked.

For an obsolete edge, edit the dependent with `swarm issue edit <issue-number> --depends-on 7,8` to supply the full replacement list or use `--depends-on=` to clear it. Then run `swarm issue approve <issue-number>` to approve the updated WorkUnit. If the prerequisite’s ledger was archived, a maintainer can restore it with `swarm repo archive restore <prerequisite-number> --apply` before retrying.

---

## Quick Reference for Repo Admins

| Daily Admin Task | Command |
| :--- | :--- |
| Sync all 10 `swarm:*` labels (`ready`, `draft`, `community`, `needs-scope`, `blocked`, etc.) | `swarm repo init --sync-labels` |
| Check repository setup and parent hierarchy guidance | `swarm repo doctor` |
| Preview `ROADMAP.md` decomposition (`Step 1..N`) without tracker writes | `swarm repo plan --from ROADMAP.md` |
| Publish parent issue and linked `swarm:draft` child WorkUnits | `swarm repo plan --from ROADMAP.md --apply` |
| Create a standalone parent issue from a Markdown file | `swarm issue parent create --title "..." --body-file EPIC.md` |
| Scan open issues, apply triage labels & normalize raw/`swarm:community` issues | `swarm repo plan --scan --apply --normalize` |
| Turn what agents learned in merged PRs into `.swarm/rules/lessons.md` entries | `swarm repo lessons --apply` |
| Lint and approve a child WorkUnit issue for agent execution | `swarm issue lint <N> && swarm issue approve <N>` |
| Approve or reject a human-gated plan | `swarm issue review-plan <N> --approve --notes "..."` |
| Inspect active leases and artifacts across the repo | `swarm issue status` |
| End an abandoned or hoarded claim, keeping its checkpoints | `swarm issue revoke <N> --reason "..."` |

---

## Related Guides

- **[GitHub Security, Branching & Agent Authorization (`docs/GITHUB.md`)](GITHUB.md)** — Configure branch rulesets, `SWARM_GITHUB_TOKEN`, and collaborator allowlists.
- **[Project & Maintainer Setup (`docs/project.md`)](project.md)** — Detailed reference for `.swarm/config.yaml` and `required-checks.yaml`.
- **[Developer & Worker Guide (`docs/developer.md`)](developer.md)** — Interactive `swarm issue stage` workflows, handoffs, and worker pools.

### Execution profiles

Execution profiles help maintainers match planning and evidence to the work.
Set size, uncertainty and risk on the WorkUnit, then configure `profiles` in
`.swarm/config.yaml`. The first matching entry supplies a prompt variant and
an evidence checklist:

```yaml
profiles:
  - name: sensitive
    match: {risk: sensitive}
    prompt_variant: sensitive
    evidence: ["Adversarial test cases", "Independent reviewer"]
```

Profiles and optional `.swarm/prompts/variants/<role>.<variant>.md` files load
from the approved base commit. They affect prompt guidance and evidence
expectations only. Plan gates, protected paths and required checks continue to
come from their existing approved policies. Unassessed WorkUnits retain their
existing prompts.

### Bounded issue recovery

Default direct issue work continues through ordinary stages to a validated checkpoint. Rejected plan findings guide bounded replacement planning; human rejection requires fresh exact-report human approval under every gate. Plan drafts and automatic repair attempts are reserved before execution, and restarting or reclaiming does not replenish them. Effective planner or developer feedback can request the applicable role within the approved contract. See [workflow recovery](WORKFLOWS.md#recovering-from-a-rejected-agent-plan) for exhausted allowances, missing reports and the separate maintainer edit and approval route. Submission remains explicit.
