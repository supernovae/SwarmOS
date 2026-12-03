# Changelog

Notable changes to SwarmOS, newest first. Upgrade `swarm` and rerun `swarm repo init` after a release to pick up regenerated workflows and templates.

## Unreleased

## v0.12.0

- Ship smaller agent guides, link skills to approved copies, and provide testers with a generated acceptance evidence template.

## v0.11.0

- Configure workflow roles with the generated config and onboarding guide, and see the selected harness, model, effort and policy in doctor and issue work dry-runs.

- Show when approved role routing differs from the target branch in direct GitHub issue work and dry-runs.

- SwarmOS versions its managed role prompts. `swarm repo doctor` and direct `swarm issue work` report when to upgrade the scaffold or re-approve a WorkUnit.

- Prepare supported project lockfiles and verify toolchains and offline packages in the selected Linux developer and tester environments before isolated issue work starts.

- Explain why direct issue submit reruns required checks when it cannot reuse validation from issue work.

- Give maintainers a local archive command for stale implementation receipts so they can recover preserved checkpoints after claim inputs change.

- Preserve automatic planner retry outcomes across GitHub state-ref timeouts and let the original claim owner recover them without running the planner again.

- Backlog waves schedule prerequisites before dependent issues that touch the same files and identify work blocked by dependency cycles.

- Add expected write paths to WorkUnits so roadmap waves and worker selection can distinguish confirmed conflicts from unknown overlap.

- Show recommended execution waves and scheduling reasons in issue decomposition previews.

- Keep canceled or unverifiable prerequisites from unlocking dependent work.

- Add a read-only weekly work report for GitHub and local repositories.

- Add `swarm repo review-lesson` so maintainers can cite retrospective and Git evidence, preview a lesson change, and recheck its patch before applying it.

- Preview and apply three-way upgrades for customized managed role prompts, and use Doctor to check committed guidance for WorkUnits pinned to earlier versions.

- Compare backlog approvals with committed upstream policy and preview or refresh one WorkUnit while preserving its checkpoint.

- Document a reproducible offline research brief and its optional follow-up roadmap.

- Show parent completion and linked child outcomes in backlog scans.

- Include verified pending pull requests when estimating declared write overlap for automatic GitHub issue selection.

- Show paths outside a WorkUnit’s expected writes in numbered Git-backed issue status and in direct issue draft PR summaries.

- Apply reviewed upstream Git roadmap revisions to existing draft issues while preserving tracker text and requiring separate approval of the revised WorkUnit.

- Retry native required-check startup failures on the same checkpoint without spending a developer repair, even when the helper returns a process exit code.

- Retry first WorkUnit approvals when an unrelated Git archive index update wins the atomic push race.

- Prioritize the selected week in GitHub weekly reports and show unavailable counts when evidence is incomplete.

- Retry transient initial Git state pushes when the expected object ID contains 401 or 403.

- Classify failures from trusted multi-package Go checks against the approved base before assigning a repair.

- Resume an imported developer repair from the original checkout after interrupted Git settlement, then continue with independent testing.

- Fix `swarm repo policy-status` and `swarm issue refresh` to use the GitHub tracker by default when the committed upstream configuration omits `tracker`.

- Run required checks that use npm ci exclusively when they share a validation checkout, including the rest of each install command.

- Native Codex readiness probes now start with their own private, empty configuration directory.

- Make the two-worker watch regression wait for both recorded handoffs before canceling the node.

## v0.10.0

- Preserve GitHub request timeout errors across HTTP cancellation races and safe retry wrappers; timed-out writes stay single-attempt.

- Synchronize native stop-failure cancellation tests on process output instead of racing immediate process exit.

- Run large storage capacity fixtures nightly and through `make stress`, keeping local and release feedback focused on functional and security tests.

- Build and verify all six release archives alongside sharded race tests, attach assets and provenance to a draft, and publish only after validation succeeds; tag runs reuse a successful preflight for the exact commit.
- Run PR policy checks on eight runners with four CLI partitions and cancel superseded PR runs, and avoid repeating the PR suite after merge.
- Remove CPU-idle termination of validation checks; retain explicit deadlines, cancellation, and process cleanup.
- Restore Windows release builds by keeping Unix device metadata behind platform-specific filesystem helpers.

v0.10.0 expands SwarmOS with maintainer-grade ledger archiving, native sub-issues and `swarm issue convert`, isolated browser and runtime sandboxing, and major reliability improvements across plan reviews, lease heartbeats, validation retries, and JSON output.

- Repair submit regression tests for validation timing output and head-bound advisory failure evidence.

- Add maintainer-only preview, verified archive, and exact restore of finished issue ledgers, with a versioned manifest, authoritative tombstones, and atomic creation fencing in both ledger namespaces.

- Add opt-in scheduled archive maintenance with `swarm repo init --archive`, managed workflow upgrades, and credential setup guidance.

- Remove potentially overflowing capacity arithmetic when merging rebase repair paths.

- Use labelled parent issues and native sub-issues by default, with organization Epic issue types available through explicit opt-in.

- Add an approved-policy browser profile for task-local Chromium previews in Linux Bubblewrap tools and native validation, using verified 2 GiB systemd 254+ scopes with literal command arguments and read-only Playwright caches.

- Show effective plan gates in issue lint and active bundles, retire merged worktrees containing recognized ignored build directories, and document native Linux child-process output capture issues.

- Add `swarm issue convert` to turn an intake issue into a validated draft WorkUnit in place, with previews, report preservation and individual versus backlog workflow guidance.

- Continue direct issue work through bounded plan revisions, preserve human review obligations and track automatic validation repair allowance across invocations; reject unchanged checkpoint drafts after human review.

- Preserve authenticated earlier plan-review findings for direct issues, show review rounds and retry recovery, and record the reserved retry count in planner telemetry.

- Show authorized sandbox tool capabilities in doctor, task dry-run and role bundles, with JSON or text dry-run output and nonblocking optional diagnostics.

- Make issue decomposition use recorded, ordered child proposals with preview, coverage checks, inherited policy, durable parent retirement, and merge-based parent reconciliation.

- Add internal coordinator-owned storage-use records and maintenance exclusion primitives, retaining unresolved uses across coordinator crashes.

- Add a read-only `swarm storage report` command with human and JSON observations of managed caches, Git storage, worktrees, branches and scratch candidates, bounded accounting, and explicit unknown or incomplete evidence.

- Always show cached storage inventory and its age in node status, including human-readable sizes and guidance when no inventory has run yet.

- Keep managed agent and validator caches near an operator-configured aggregate budget with throttled, idle-use maintenance and actionable storage diagnostics; task and worktree cleanup remains explicit.

- Run required checks with checkpoint instruction content, restore active-task pointers afterward, and stop automatic repair when checks pass in the candidate's checkpoint checkout.

- Fix human CLI next-step guidance and prioritize stale human plan approval before validation repair recovery.

- Register coordinator-owned cache and scratch lifetimes with durable storage-use evidence, retaining interrupted and legacy coverage conservatively.

- Add coordinator-only preview and safe reclamation of registered idle caches and abandoned temporary storage under storage-use exclusion.

- Add preview-first `swarm storage cleanup` with JSON reports, repository scopes, merged-task retirement and admitted idle host storage reclamation.

- Add approved-base browser-profile access through owned stdio tools for native Linux Codex developer and tester runs, retaining native shell network isolation.

- Preserve the rejected plan review's identity in recovery guidance after an automatic retry.

- Prepare an isolated, prefetched Go module cache for live Bubblewrap tests while keeping sandbox dependencies read-only.

- Let cache maintenance reclaim eligible idle caches with partial byte accounting, and isolate test storage-use ledgers from operator state.

- Recover interrupted local storage uses with complete Bubblewrap PID-namespace evidence during applied cleanup and automatic maintenance, while retaining native, mixed and unknown consumers and restarting automatic idle retention.

- Compact finished storage-use history and isolate damaged records so busy caches no longer stall cleanup of other idle resources.

- Fix live sandbox test cache ownership and native completion fixture setup.

- Give Full validation dedicated CLI test and race steps with 30-minute timeouts while keeping other packages at 15 minutes.

- Keep automatic Git maintenance out of CLI test repositories to prevent clone and cleanup races.

- Fix storage cleanup with hidden ledger refs by reading the trusted repository layout while preserving complete snapshot checks.

- Fix PR revision recovery by allowing explicit planning and review before rebasing, with source preservation checks and ordered recovery guidance.

- Require structured, cumulative findings in agent plan reviews and deliver only open blockers to replanning agents.

- Show issue submission readiness as required checks, acceptance evidence, and external verification; block publication until acceptance evidence is complete.

- Assign expensive acceptance checks to one role, estimate their duration, and reuse recorded evidence across roles while preserving coordinator validation.

- Fix the CLI process exit-code test fixture to supply acceptance evidence before submission.

- Fix native helper dispatch in agent and workflow tests and give `make race` a 30-minute test timeout.

- Configure the repository tracker with `tracker: github` or `tracker: local` in `.swarm/config.yaml`; commands no longer accept the backend flag.

- Repair CLI lifecycle test fixtures for acceptance evidence and structured plan review findings, preserving refusal coverage for incomplete reports. Completed fork submissions can be retried without treating imported validation as trusted.

- Let storage cleanup reclaim independently proven resources when physical discovery reaches its budget, report the exhausted discovery areas, and explain how to register repositories when `--all-repos` has none.

- Reuse Go build caches across sandbox checkout paths and trim each repository's agent or validator Go cache above 10 GiB after its consumers finish.

- Summarize tool capabilities in `swarm repo doctor` by default, keeping failure actions visible and full reports available with `--capabilities`.

- Show recorded issue completion, claim expiry, and the next command in status, plus claim, resume, and validation reuse guidance in work previews.

- Detect tester-resume candidate changes before required checks, retain findings and completed check failures, and show the developer recovery command with changed paths.

- Guide developers and testers to their own results file when a completed run returns an unowned active file, while preserving scratch-log guidance and import restrictions.

- Fix fork submissions losing previously recorded trusted acceptance evidence while recording their validation report.

- Reuse eligible passing checks when a continued issue needs fresh tester acceptance evidence, avoiding unnecessary check reruns.

- Update the human plan approval regression test to expect status to recommend resuming work after approval.

- Require the full CLI test package in repository validation and document required versus full-suite test coverage.

- Stop direct issue planning when the planner identifies a WorkUnit correction that requires maintainer editing and reapproval.

- Allow direct claim owners to release an edited WorkUnit while preserving claim fencing and approval checks for fork release and other mutations.

- Keep long runs alive through temporary heartbeat transport failures and renew claims only near expiry, preserving fencing and renewal limits.

- Keep volunteer nodes working after an issue stops, hand off its claim for later continuation, and report the reason and next step.

- Preserve tester FAIL and BLOCKED findings and route direct issues through the bounded developer repair workflow.

- Return automatic plan and validation-repair retry reservations when a role run ends in a classified provider failure, timeout, or cancellation before producing a result.

- Retry complete required validation once for flaky-only or infrastructure-only failures before spending a developer repair round.

- Carry rejection reasons and elapsed timeout diagnostics into the next same-role direct-issue prompt, including successor claims for the same task.

- Release direct issue claims when planning stops for WorkUnit correction, splitting, or exhausted retries, and point retry recovery to an explicit maintainer decision.

- Show claim recovery commands for expired claims, link submitted issue status to its PR, and explain owner release and maintainer revoke options.

- Keep ready-work selection moving past pending PR revisions and exhausted plan retries, and report skipped issues with recovery steps in text and JSON output.

- Honor GitHub primary rate-limit resets, retry explicitly rate-limited REST mutations, and retry GET requests after HTTP 500 responses.

- Preserve the original direct-issue plan review task and append the exact validation error when retrying a malformed review.

- Run required checks before the tester for fresh direct-issue candidates, sending failed checks straight to repair.

- Make JSON output consistent for onboarding, fork request status, storage reports, project plan failures, PR status failures, and issue claims; storage cleanup JSON version 2 uses snake_case report keys.

- Make storage reports, issue cleanup summaries, and repository archive output easier to read; add `swarm storage report --details` for resource observations.

- Remove unused changed-package validation bookkeeping and selection helpers.

- Reduce coordinator state reads to one remote Git request when the state and archive objects are already local, while preserving archive admission and namespace checks.

- Reuse checked claim state during stage admission, review startup, resume, and heartbeat startup to reduce coordinator reads while preserving fenced writes.

- Warm validator caches with empty Go test selection instead of running the full checks twice; skip unsupported warm-up commands.

- Batch Git issue-state reads when choosing the next task, with bounded refresh retries and per-issue fallback when the snapshot is unavailable.

- Bound stalled coordinator Git reads and GitHub REST requests, add Git HTTP low-speed limits, and honor cancellation during default-branch discovery.

- Skip unchanged fenced state writes and redundant audit-comment and label updates, reusing the issue snapshot fetched for approval.

- Reuse immutable base-file reads, Git common-directory lookups, and executable digests within each command while verifying fresh executable bytes before every inspected agent launch.

- Extend required-check budgets using passing run history, use explicit deadlines for checks, and guide resource-limit failures to rerun checks without spending a developer repair round.

- Run required validation checks concurrently with a CPU-based worker bound while preserving policy-ordered reports and progress.

- Keep tester acceptance evidence when the same owner reclaims an unchanged issue candidate, and recommend the full work flow when evidence is missing.

- Report a bounded infrastructure failure cause in required-check output when native launch or teardown fails.

- Remove finished storage uses and their evidence immediately when completion is recorded, keeping ledger records small.

- Preserve optional planner investigation decisions in reviewer bundles while retaining strict artifact ownership checks.

- Fix CLI regression fixtures for storage output compatibility and validation recovery command selection.

- Fix stale CLI regression fixtures for manual plan staging and issue status guidance.

- Fix small defects found in a project audit: `swarm issue stage --phase plan` no longer follows a symlinked `PLAN.md` or `TEST_PLAN.md`; a failed validation-repair reservation reports its real cause instead of "allowance exhausted"; an unchanged re-plan is detectable as `ErrPlanUnchanged` so its next step is shown; fork coordinator errors keep their identity across the transport regardless of capitalisation; and several hints, help strings and docs now name real commands and current behaviour. `swarm issue epic` stays as a hidden compatibility alias of `swarm issue parent create --epic`.
  Make the `internal/cli` test suite independent of the machine it runs on: tests no longer start agent programs (`claude`, `codex`, `opencode`, `omp`) that happen to be installed, which was most of the package's run time on a developer workstation.

- Honour a required check's configured `timeout` up to one hour instead of silently capping it at 15 minutes, and give the full `cli-regressions` check 30 minutes so a slow but healthy run is no longer thrown away.

- Keep the required `cli-regressions` check inside its 15-minute limit when validation runs in the native sandbox: the check now runs the `internal/cli` tests eight at a time instead of inheriting the sandbox's two-processor default.

- Fix issue work stopping at the checkpoint with "completion inputs changed" after `swarm issue approve` on a new base dropped a checkpoint the base already contained; the finished implementation is now preserved and checkpointed on the same task branch.

- Speed up task validation and CI by adding diff-aware `scope`/`paths` and `tier: ci` check policies, sharing per-run scratch Go build caches across checks, parallelizing isolated CLI tests, and splitting `cli-regressions` across CI shards.

- `swarm issue work` and `swarm pr work` now accept a developer run that renames a file when the approved PLAN.md has a line such as `- Rename old/path.go to new/path.go`. Before, only a delete line authorized removing the old path, so a planned rename was refused as an unplanned deletion.

- The planner prompt now tells the planner how to write a line that lets the developer remove a file: `- Delete path/to/file.go` or `- Rename path/to/old.go to path/to/new.go`. These lines may also say "existing" before the path, as in `- Rename existing old.go to new.go`. The rejection message for an unplanned deletion now shows the rename form too.

- Concurrent required checks no longer fail with `native pre-exec handshake: native reservation write: storage evidence lock: context deadline exceeded` while another check deletes its scratch directory. The deletion used to hold a lock that every check's sandbox startup also needs.

- Harden isolation and projections: the Linux trusted-local reviewer boundary now hides host runtime state directories; the issue audit comment carries the validation result table without raw check output; a node ID derived from the local hostname is no longer recorded in coordination state; and fork phase updates accept only the active status.

- Make storage output readable: the per-run storage notice appears only when caches are over the target, finished tasks are waiting, or disk space is low, and it shows sizes in GiB with one preview command that works on the host. `swarm storage cleanup` now prints a short summary grouped by reason, says when tasks can only be checked with `--apply`, no longer repeats its error, and lists every item with the new `--details` flag.

- Planner and reviewer prompts now ask each plan to name the execution paths (backend, harness and OS) a runtime criterion covers and to show from source that each path can support it, and to give every step a checkable result, so a plan that assumes a capability a path lacks is caught at review instead of during implementation.

- Trim each role prompt: the `swarm` command manual is indexed instead of inlined, developers and testers see check names and protected paths rather than the full policy, passing coordinator validation reports stay out of Prior Artifacts, and an execution profile without a role variant renders no empty body.

- Add an optional verification-only credential for fork coordinator metadata and bounded Git reads while retaining default Actions write authority.

- Fix `TestGatewayPostRetryBudget` to use an explicit mocked `api.RESTClient` instead of `NewGitHubTracker`, avoiding process-wide token-cache and `gh` auth dependencies in secret-free validation runs.

- Reuse the verified admission snapshot in `RunAgentReview` and replace duplicate `GetCurrentState` plus `CheckClaim` reads in `attemptRunner` with a single `CheckClaimState` load.

- Bound exhausted HTTP error response reads in `githubRetryTransport` to 1 MiB and place `inventoryTransport` below `githubRetryTransport` so storage inventory requests discard non-2xx bodies before retry exhaustion can buffer unbounded streams.

- Widen the short check-deadline fixture in `TestRequiredCheckLimitDoesNotRepair` from 50ms to 500ms so shell startup jitter under `-race` does not flake continuation checks.

- Preserve `context.DeadlineExceeded` (`net.Error` timeout typing) in `githubRetryTransport` when `http.Client.Timeout`'s request context deadline wins the timer race against `setRequestCancel`.

- Align `forkPollTimeout` in `TestIssue322GitHubCommands` to 30s (matching the other CLI fork fixtures) so parallel Git subprocess load in full CLI test runs cannot starve the 1s poll deadline.

- Stabilize `-race` timing in `TestHeartbeatStartupWaitsForTick` (via `synctest.Test`) and widen the short check-deadline fixture in `TestRequiredCheckLimitNextAction` from 50ms to 500ms.

## v0.9.0

v0.9.0 makes issue and PR workflows more reliable with checkpoint recovery, clearer progress and retry guidance, and less repeated validation. Public personal-fork contributors gain trusted upstream plan reviews and approval continuity through implementation and PR revisions.

- Support repository and WorkUnit target branches, binding approval, worktrees, validation, and PR publication to the selected branch and rejecting PR retargets.

- Test every fork operation against the frozen v0.8.0 coordinator protocol, including released results and optional request fields.

- Explain validation failures outside bounded rebase repair scope and allow authenticated maintainers to select exact repair files per invocation.

- Check changelog fragment format in make check and CI tests so malformed fragments fail on the PR that adds them.

- Split workflow execution into named phases while preserving claim fencing, review gates, and validation repair behavior.

- Issue and PR submission now show advisory warnings for missing or unmet acceptance evidence reported by the tester, including in JSON output.

- Fix changelog folding into existing release sections and clarify the one-bullet fragment rule.

- Add regression coverage for permissions granted to local reusable workflow jobs.

- Allow creating and editing WorkUnits with an empty Constraints section while preserving required headings and acceptance criteria.

- Add an opt-in public personal-fork lifecycle regression driver with offline safety tests, manual approval pauses and a developer guide.

- Fix reviewer boundary tests to recognize independently confirmed Bubblewrap namespace unavailability in nested agent sandboxes.

- Fix GitHub `swarm issue create --ready` to send a valid labels array and complete normal approval.

- Add a dormant Bubblewrap dependency transport boundary with an inspecting HTTPS registry proxy and temporary public trust stores; ecosystem restore adapters remain disabled.

- Retry an unchanged completed issue or PR implementation with `work --phase test`, running the tester and all required checks without rerunning the developer.

- Bound coordinator Git fetch, push and ls-remote so stalled transports return with retry guidance; interrupted pushes are reported as an unknown outcome and never retried blindly.

- Show safe role activity ages and coordinator operations in progress heartbeats during issue and PR work.

- Bound Go runtime and build concurrency in Linux native agent commands and worker checks to improve reliability within existing process limits on high-core hosts.

- Bound generated PR descriptions while preserving durable evidence and maintainer prose, and report required description update failures before recording submission.

- Retry transient state-ref commit_refs failures with bounded backoff and authoritative remote-head verification while preserving the original CAS fence.

- Recover preserved checkpoints after reapproval with explicit `swarm issue reconcile --checkpoint`, using read-only previews and normal fenced claim acquisition for GitHub and local coordination. Failed checks preserve the candidate and keep the authorized claim available for retry or `swarm issue release`; local recovery requires a candidate descending from the recorded predecessor.

- Add narrow, read-only installed Maven and Gradle runtime snapshots to Linux harness-tools restore boundaries, with fixed public JDK metadata and fail-closed layout validation.

- Close restore connections reliably when client acceptance or upstream dialing races shutdown.

- Preserve complete rejected-run text recovery patches when binary or large files are verified unchanged.

- Verify pure-Go restore helper builds before launch and classify host process-limit rejection per invocation without changing production limits.

- Show remaining claim time after issue/PR staging and issue validation, with targeted renewal guidance when time is short.

- Plan and independently review an explicitly selected preserved issue checkpoint before reconciling it, using trusted repository policy and existing isolated planners.

- Resume clean unpublished local issue checkpoints when fresh coordinator creation and approval evidence proves eligibility, preserving claim, approval, and publication fences.

- Show linked-issue maintainer review commands when automatic plan retries are exhausted, including during PR revisions.

- Include the pure-Go Linux restore helper with local Make builds and installs and Linux amd64/arm64 release archives.

- Guide fork contributors to upstream maintainer approval when their plan review is advisory.

- Recover late public-fork coordinator responses with `swarm --fork fork-coordinator request-status <issue> <request-id>`; timed-out requests report an unresolved outcome and the concrete recovery command.

- Reuse isolated CLI fixture seeds and align CI package timeouts and bounded test concurrency to unblock required validation.

- Separate mandatory PR regressions from shared nightly and exact-commit release full validation.

- Run candidate validation checks once and show check, preparation, and reuse timings in validation reports and pull requests.

- Assign required verification to the coordinator while agents run focused checks and reuse applicable passing results after independent review.

- Reuse exact passing checkpoint reconciliation checks at submit and show progress during checkpoint planning, review and reconciliation.

- Stop issue and PR required checks when the independent tester explicitly reports failure or blocked implementation.

- Let upstream maintainers run trusted agent plan reviews for public personal forks while contributors retain their leases.

- Keep trusted upstream fork plan approval valid through fenced implementation checkpoints and PR revision progress.

- Mirror WorkUnit dependencies to GitHub blocked-by links, order published sub-issues, and report native dependency drift in issue lint.

- Document hands-on issue and PR work, record interactive staging provenance, and show role production summaries while keeping local aliases out of generated PR evidence.

## v0.8.0

v0.8.0 is about getting work across the line without hand repairs. Rebases resolve and repair routine conflicts, approvals follow main forward when nothing that matters changed, abandoned claims and checkpoints have maintainer commands to clear them, and validation fails fast with the failing tests in view. Fork contributors can keep the `origin`/`upstream` layout `gh` creates, and projects that prefer a tidy branch list can move SwarmOS's ledger refs under `refs/swarm/`. Upgrade `swarm` and rerun `swarm repo init` to pick up the regenerated workflows and templates. Sandboxes now get per-repository, read-only dependency and build caches for Go, Rust, Node and Python, filled on the host from the approved base, and mount only the toolchain directories they need. Agents get a trusted repair brief when checks fail and can repair within the same run, WorkUnits carry size, uncertainty and risk dimensions that select leaner prompts for small tasks, and every role run records its time, tokens and model.

- Show bounded, terminal-safe failed-check output and Go failing test names during repository, issue, and PR validation and submission. JSON failed-check outcomes include `output_tail` and `failing_tests`.

- `swarm issue submit` reports target-branch drift and the behind count before publishing. Conflicting submissions still open a draft PR, with conflicted paths and a numbered `swarm pr rebase <PR> --resolve` recovery command in the terminal and PR description. Unavailable freshness checks are skipped, and JSON output includes `base_freshness`.

- Fresh same-repository claims start at the current default-branch tip when task, committed policy tree and ancestry checks pass. Existing plan evidence requires authenticated review carry; human gates require explicit approval of a moved base. Queued work reports and skips fresh candidates needing approval, including stale task approval at an unchanged tip.

- Extend `swarm pr rebase --resolve` with recorded per-conflict micro-plans, trusted post-rebase validation, and bounded local repair (default two attempts, configurable with `lease.rebase_repair_limit`). Successful runs print the explicit submit command. Eligible maintainers can re-pin unchanged task/policy approval automatically; policy changes require explicit approval before unchanged plans receive a fresh agent review. Fork workers retain explicit maintainer approval and review steps.

- `swarm pr rebase <PR> --resolve` lets the configured developer agent resolve routine rebase conflicts. At each conflicted commit the agent gets one turn on a disposable workspace holding only the conflicted files, both sides, the WorkUnit, and the approved plan. SwarmOS accepts edits limited to those files with no remaining markers, stages them, and continues; anything else leaves the rebase paused as before. Resolutions appear in `pr status` and the PR's rebase context, and `pr work` and `pr stage` now point at a paused rebase's recovery commands.

- Feed current-head failing and cancelled PR checks into `swarm pr work` through quoted `.swarm/active/CI.md` evidence, including annotations and bounded GitHub Actions log tails. `pr status` notes when evidence will be available.

- Fail no-op and explicitly blocked implementations before testing, and refuse empty issue submissions with a recovery command.

- Add `swarm issue work --instructions` and record delivered operator guidance in role reports, status, and PR review evidence.

- Replan after requested changes, mark earlier role attempts as superseded, and keep unmerged lessons out of agent system prompts.

- `swarm issue edit` replaces selected WorkUnit sections on GitHub and local backends, previews diffs and approval impact, lints before writing, and blocks active claims. Changed contracts require separate approval.

- Protected paths now cover the files that become part of agent instructions: `.swarm/project.md`, `.swarm/architecture.md`, `.swarm/conventions.md`, `.claude/commands/**`, `.opencode/commands/**`, `AGENTS.md`, and `CLAUDE.md`. New repositories get them from `swarm repo init`; existing repositories can add them to `.swarm/validation/required-checks.yaml`. Agent work that needs to edit them sets `allow_harness_changes: true` on its WorkUnit.

- Maintainer pull requests can change protected policy without failing CI. `swarm repo validate --protected-paths report` lists the changed protected files, notes when `.swarm/` policy changed, and still runs every required check; the generated workflow uses it only for maintainers' own branches, keeping agent branches, forks, and other authors on strict enforcement. SwarmOS's own CI now runs this check with a validator built from the trusted base.

- Agent run budgets now support approved global and per-role durations, with a 60-minute default and a warning before the deadline. Interactive native sessions exclude waits for operator input and have a four-hour wall cap; native Codex and Bubblewrap preserve bounded timeout patches for manual recovery. OCI uses wall time and reports that no timeout patch is available. Required-check deadlines are unchanged.

- Re-approving an issue on a newer base drops a checkpoint whose commits are already contained in that base. Resuming moves clean local work forward and retains the original remote head as the next publication fence; checkpoints with unique commits remain preserved.

- Approved plans can carry across descendant PR rebases when the WorkUnit and committed policy tree are unchanged. Fresh validation and explicit submission remain required; status explains when a new plan cycle is needed.

- Rebase status and PR updates include heads, bases, conflict paths, and Git patch identity. Claim and interrupted-rebase errors include recovery commands, and Git errors render carriage returns cleanly.

- Contributors whose `origin` is their personal fork and whose `upstream` is the project (the layout `gh repo clone <fork>` and `gh repo fork --remote` create) can now use swarm without renaming remotes. Pass `--upstream-remote upstream`, or save it once with `swarm --upstream-remote upstream node init` (the `upstream_remote` node profile setting). swarm then reads and writes coordination state, approved bases, and same-repository task branches on that remote, and with `--fork` uses `origin` as the fork remote unless `--fork-remote` names another one. Before any write, swarm checks that `origin` is a repository you own and can push to and that it is a different repository from the project. If a check fails, the error names the remote and the fix. Without the setting nothing changes: `origin` is the project and the fork remote defaults to `fork`.

- `swarm issue cleanup --apply` retires clean merged issue and PR worktrees and local code branches, with per-resource results and exact-tip branch deletion. Local backends need no origin; dirty or unsafe worktrees and their branches remain available.

- `swarm issue work`, `swarm issue validate`, and `swarm pr validate` first run `go test` on the packages changed since the approved base, and their in-module reverse dependencies, before a required `go test ./...` check. A failure there stops validation early and names the packages. A pass always continues to the unchanged full check, which decides the result. Submit, staging, `repo validate`, and CI are unchanged.

- `swarm issue work`, `issue submit`, `pr work`, `pr rebase`, and `pr submit` report why they stopped. Their `--json` failures add an advisory `next_action` (`reason`, literal `argv`, `human_required`), and the process exits with `3` for `changes_requested`, `4` for `needs_approval`, or `5` for `conflict`. Other failures still exit `1`, and successful runs, including human-gate pauses, exit `0` without `next_action`.

- **`**` in protected paths matches at any depth:** `**/.gitattributes` now also protects `.gitattributes` at the root and in nested directories, and `a/**/b.yaml` matches `a/b.yaml` and `a/x/y/b.yaml`. Previously `**` matched exactly one directory there, so those files could change without tripping the protected-path check. Trailing `dir/**` and ordinary patterns match as before. A malformed pattern in the trusted policy, such as `[`, now fails validation with an error naming it instead of silently matching nothing.

- `swarm pr status` now lists open code-scanning alerts (for example, from CodeQL) on the PR's merge ref with rule ID, severity, `path:line`, and message, and `--json` includes them under `result.code_scanning`. When checks fail, `swarm pr work` adds the same alerts to the developer's `.swarm/active/CI.md`. Alert text is escaped and size-limited, at most 50 alerts are shown with a count of the rest, and a token without code-scanning access reports `unavailable (no access or not enabled)` without failing either command. Check metadata in `CI.md` now reserves 512 bytes for these notices.

- Use independent changelog fragments and `make changelog VERSION=x.y.z` to keep parallel changes from conflicting.

- `swarm issue cleanup --apply` now retires original issue worktrees and local branches at recorded checkpoint ancestors of a verified merged PR tip, including PRs revised after submission.

- `swarm issue cleanup --all-merged` previews every local issue and PR worktree with a reason for each resource, using one pull request listing. With `--apply` it retires eligible resources one issue at a time through the single-issue checks, keeps going after a failed issue, and prints retired, retained, and failed counts per issue and in total. `--json` prints one summary.

- Save a bounded, redacted, and escaped tail of a failed agent run's output to a private local log under the user state directory. `swarm issue work`, `swarm pr work`, and `swarm pr rebase --resolve` failures, including `--json` errors, report only the log's path and size. Logs older than seven days or beyond the newest 20 are pruned.

- `swarm issue cleanup --apply` now retires original issue worktrees and local branches after a PR was rebased with `swarm pr rebase`, including rebases that resolved conflicts and changed patch identity, when the worktree is at the old head of a coordinator-verified rebase chain that reaches the merged tip. A worktree at an earlier checkpoint that is only an ancestor of a rebase's old head is now retained.

- `swarm pr rebase` and `swarm pr status` now warn with `no longer changed: <path>` when a rebase, conflict resolution, or repair leaves a path the PR used to change identical to the new base, and record the paths as `last_rebase.dropped_paths` in the rebase evidence.

- `swarm pr submit` now refuses a PR revision that has an approved plan but no new commits, for example after a failed implementation step, and keeps the plan and review. Run `swarm pr work <PR> --phase implement` (`swarm --fork pr work <PR> --phase implement` for contributors) to resume without re-planning.

- `swarm issue work` and `swarm issue claim` now fast-forward an untouched task worktree to the newly approved base after re-approval, instead of failing with `expected checkpoint`. The branch moves with a compare-and-swap. The plan, test plan and review come from authoritative state. Worktrees with commits or edits are still refused, and the error now names the recovery commands.

- When a failed check's output is too long to show in full, validation now prints each Go `--- FAIL:` line and its indented messages first, followed by a shorter tail of the output. The text and `--json` `output_tail` keep the same size limits and show a `[swarm: output truncated]` marker where output is cut. Previously, unrelated output printed after the failures could push the failure messages out of the tail.

- `swarm repo init` and task worktrees support an `AGENTS.md` or `CLAUDE.md` that is a relative symlink to a regular file inside the repository, such as `AGENTS.md -> CLAUDE.md`. Init writes its marked SwarmOS section into the linked file once and keeps the link; task worktrees add and remove a single pointer block. Links that leave the repository or lead to a directory, special file, or missing file are refused before any write.

- `swarm --fork issue status` works again against an upstream coordinator running a swarm release from before claim budgets. Status now prints `claim budget: unavailable from upstream coordinator` and the rest of the task details, and `--json` reports `"claim_budget_unavailable": true` with no `claim_budget` instead of failing with `upstream coordinator did not supply claim budget`. Fork-mode work against such a coordinator times its wind-down from the current lease expiry and keeps a reserve of a third of the lease duration. The coordinator still decides every renewal and claim check. When the coordinator does send a claim budget, output and behavior are unchanged.

- In `--fork` mode, a GitHub server error (5xx) or timeout while posting a coordinator request no longer leads to a duplicate request. Each request comment now carries a random request nonce in a hidden marker on its summary line, outside the request details. After an ambiguous post, swarm looks through the issue's recent comments for that nonce and continues with the comment it finds. If the comment is not there, swarm posts it once more. It never posts a third time, and if it cannot tell whether the request was posted, it says so and gives the nonce. Comment reads that fail with a server error or timeout are retried briefly, and an error that persists names the request. The nonce is only used to match the comment; coordinators ignore it and still check every request against GitHub and coordination state. The request details are unchanged, so released Fork Coordinator workflows keep accepting these requests without an update. If a coordinator ever rejects a request it cannot read, swarm now reports that rejection right away instead of waiting for the timeout.

- `swarm issue status` and `swarm pr status` no longer report a task worktree as dirty when its only change is the SwarmOS pointer block in `AGENTS.md` or `CLAUDE.md` (including a generated `CLAUDE.md` and linked instruction files). Any other edit, including text outside the block, still shows as dirty.

- Maintainers can now discard an abandoned task checkpoint with `swarm issue discard-checkpoint <issue> --expected-head <sha>`. Use it when an unsubmitted checkpoint should not be continued, for example after the WorkUnit was edited and re-approved on a base the checkpoint does not descend from. Before, `swarm issue claim` and `swarm issue work` failed in that case, and the only fix was editing the ledger by hand. The command needs the same authority as `swarm issue approve`. It is refused while the issue is claimed, has a pull request, or holds a fork contributor's checkpoint. The discarded commit stays reachable under `refs/heads/swarm-checkpoints/issue-<n>/<sha>`, and `swarm issue status` lists it. The next claim starts on a fresh branch at the approved base and plans from scratch. A local worktree still holding the old attempt is moved aside unchanged. When provisioning hits a checkpoint that does not descend from the approved base, the error now names this command. Works on the GitHub and local backends in same-repository mode.

- Coordinator commands run from inside a task or PR worktree (by `cd` or `--root`) now use the main checkout, with a one-line notice, instead of creating nested worktrees under `.swarm/worktrees/issue-N/.swarm/worktrees`. When the main checkout cannot be verified, the command refuses before writing anything and asks you to cd to the main checkout or pass `--root`.

- Reject developer and tester changes to protected files and approved plan inputs before importing returned work, leaving the worktree unchanged when a run is rejected.

- **Ledger refs out of the branch list:** a new `ledger_namespace` setting in `.swarm/config.yaml` chooses where issue state, checkpoint retention, and fork contributor indexes live. `branch` keeps `refs/heads/swarm-state/`, `swarm-checkpoints/`, and `swarm-contributors/`, and is what existing configurations without the key get. `hidden` uses `refs/swarm/state/`, `checkpoints/`, and `contributors/`, which stay out of the branch list and the "Compare & pull request" banner, but GitHub rulesets cannot protect them. `swarm repo init` writes `hidden` for new configurations. SwarmOS reads the setting only from the upstream default branch, and stops with an error naming both refs when a ledger ref exists in the namespace it did not select. Task branches stay branches. `swarm repo migrate-refs` moves an existing repository's ledgers in one atomic, leased push; see [Ledger ref namespaces](docs/GITHUB.md#ledger-ref-namespaces).

- Add `swarm issue revoke <issue> --reason <text>` so maintainers with `approve-task` permission can end an abandoned claim on the github backend. Revoke records the maintainer and reason in authoritative state, removes fork claims from the contributor's active-claim index in the same atomic push, keeps approval, artifacts, and checkpoints, and fences the previous holder's writes.

- Same-repository claims and renewals are now capped at the approved `lease.duration`, as in fork mode; a longer `--duration` is clamped and shorter requests are kept.

- `swarm issue approve` prints the `swarm issue lint` shape and hints before approving, and planners see the approved total claim budget. A plan that contains the line `Split recommendation: required` stops `swarm issue work`, `swarm pr work`, and `swarm node run` after planning, without review, implementation, or a FAIL verdict, and prints the `swarm issue decompose` command for the linked issue.

- Catch lint and format failures before CI. `swarm repo init` adds a gofmt `fmt` required check for Go repositories, and `swarm repo doctor` warns, with a suggested `required-checks.yaml` entry, when a GitHub workflow runs gofmt, `go vet`, staticcheck, golangci-lint, eslint, `prettier --check`, ruff, `black --check`, `cargo fmt --check`, or `cargo clippy` but no required check does. The warnings never fail doctor or edit policy. The shipped developer prompt asks agents to run every required check before finishing. Host-executed required checks now share a persistent, SwarmOS-owned Go build cache per repository under the user cache directory, separate from your own `GOCACHE` and never mounted into sandboxes.

- `swarm issue submit` and `swarm pr submit` reuse a passing validation from the same claim when the exact tree, base, policy, claim, and swarm build are unchanged, printing its age and short tree SHA and noting the reuse in the PR description; any mismatch, a prior failure, or a `dev` build validates as before.

- Fix `swarm` heartbeats reporting a deliberate stop as a failure when the stop landed while the heartbeat was loading claim state.

- Show failed required-check diagnostics (output tail, failing Go tests and their FAIL blocks) at the end of `swarm issue work` and `swarm pr work`, in text and `--json`, as validate and submit already do.

- Keep PR approval unchanged when rebase plan review refuses, block revision work outside its approved baseline, and guide plan recovery through PR commands.

- Tell developer agents to record notes, test results, and blocked checks in `.swarm/active/IMPLEMENTATION.md`, and when a developer run is rejected only for writing `VALIDATION.md`, suggest a rerun command with matching `--instructions`.

- Sandboxes no longer see your host-wide Go module cache: each repository gets its own read-only module cache, filled on the host from the approved base's `go.mod` and `go.sum` before agents or validation start, and a missing module stops the run before it claims work. Ecosystems without a fetch-only download keep read-only host caches, `swarm repo doctor` and `swarm node status` report each ecosystem's mode, and `share_host_dependency_caches: true` in the node profile restores the shared Go cache.

- Sandboxes now mount only the toolchain directories they need: a bin directory on PATH such as `~/go/bin` or `/opt/<x>/bin` no longer exposes its parent, and home toolchain paths must match whole path components (so `go/binaries` or `.dotnet-x` are no longer admitted).

- Rust repositories with a `Cargo.lock` get a per-repository, read-only Cargo cache instead of your host-wide Cargo registry and git caches, filled on the host by `cargo fetch --locked` from the approved base's manifests without running build scripts, rustc wrappers or repository toolchains; a dependency that cannot be fetched stops the run before it claims work.

- Node repositories with a `package-lock.json`, `pnpm-lock.yaml` or `yarn.lock` now get their own read-only package cache, filled on the host from the approved base by `npm ci --ignore-scripts`, `pnpm fetch` or a script-free Yarn install, so sandboxes no longer see your host-wide npm, pnpm, Yarn or Bun caches. No package script runs and no token reaches the prefetch, git-hosted dependencies are refused, and a missing package stops the run before it claims work, naming the package.

- Python repositories with a root `uv.lock` or `requirements*.txt` get their own read-only wheel cache, filled on the host before agents or validation start by `uv export` and `pip download --only-binary=:all:`, so no package code runs; sdist-only dependencies and requirement lines that would build are reported before the run claims work, and Python repositories without either file keep read-only host caches.

- `swarm issue create --allow-harness-changes` and `swarm issue edit --allow-harness-changes=true|false` set a WorkUnit's permission to edit protected harness paths, and `swarm issue lint` reports it. Changing the permission on an approved WorkUnit requires approving it again.

- Write a trusted `.swarm/active/REPAIR.md` when required checks fail, classify each failing Go test as a regression, pre-existing at the approved base, or flaky by rerunning only that test, stop for a maintainer when every failure is pre-existing, and show the classification in `swarm issue status` and `swarm pr status` (text and `--json`).

- Repair a failed validation within the same `swarm issue work` or `swarm pr work` run: up to `lease.validation_repair_limit` developer rounds (default one, zero disables), each a fenced checkpoint followed by the full trusted checks, with `repair 1/1` progress and `validation_repair_exhausted` or `validation_repair_no_changes` next actions (exit `3`).

- Reuse compiled Go, Rust and C/C++ output across agent runs and validations, with separate per-repository caches for agents and the validator. Only trusted warm-up of the approved base writes the validator cache.

- Developer and tester agents now run the test plan commands and changed-package tests first, and run the full test suite at most once at the end when the test plan requires it; the coordinator still reruns every required check.

- Let CI policy validation accept protected-path changes in an agent pull request whose WorkUnit was approved with `allow_harness_changes: true`, verified from the issue's authoritative swarm state for the exact PR head, with the token kept out of the step that runs checks; fork pull requests and unlinked branches stay strictly enforced.

- Give WorkUnits using the compact profile a compact plan (cause and files, smallest change, acceptance-to-test mapping, risks; about 150–250 words) and a compact review (verdict plus actionable findings, no audit table), and sync the repository planner and reviewer prompts with their templates.

- Planners end PLAN.md with a HANDOFF section (entry points, tests to extend, focused commands, checked assumptions, reopen conditions, and a searched "What this change breaks" list), developers hand their changes, gaps, and command results to testers through IMPLEMENTATION.md, and both roles verify handoffs against source as evidence rather than authority.

- Record per-run timing, harness-reported token and tool usage, repair and re-plan counts, and the actual model and effort for each artifact-producing role run, shown in `swarm issue status`, `swarm pr status` (text and `--json`), and the Draft PR evidence; values a harness does not report, including tokens and model from isolated Claude Code and Codex runs whose session logs are off, show as `unavailable`.

- Keep role system prompts small: project, conventions, goals, rules, and validation policy stay inline, but skills are listed in an index and only inlined when their `roles`/`workflows` front matter selects the active role and workflow. Large architecture documents are referenced by section from `.swarm/active/ARCHITECTURE.md`, and the WorkUnit now appears only in `WORKUNIT.md`.

- `swarm issue work`, `swarm pr work` and each `swarm node run` task now inspect a harness's version and interface once per command for every role sharing the same executable and approved config. A changed executable (path, size, modification time or content) or config inspects again. Role authorization, authentication, executor checks, boundary canaries and validation preflight still run every time.

- `swarm issue work --next`, `swarm issue claim --next`, and `swarm node run` now prefer ready WorkUnits whose likely file and package touchpoints do not overlap active claims, print why a task was chosen, and report the advisory overlap score in `--json`; equal scores keep the existing ready order, and overlap never refuses a claim.

- Let Claude Code and Codex agent entries set an optional `effort:` from a fixed per-harness allowlist (Claude: `low`, `medium`, `high`, `max`; Codex: `minimal`, `low`, `medium`, `high`), passed as `--effort` or `-c model_reasoning_effort` and recorded with the model in run provenance; other harnesses and unknown values fail config validation.

- Add maintainer-approved size, uncertainty and risk dimensions with policy-selected execution prompts and evidence expectations; gates and required checks stay unchanged. The repository policy update requires in-flight claims to refresh their policy approval.

- Re-approving a human-gated issue on a base whose `.swarm/` policy changed now keeps its approved plan and test plan instead of deleting them. `swarm issue status` reports the changed policy paths, and a maintainer approves the kept plan again with `swarm issue review-plan <issue> --approve`.

- The Go dependency prefetch now covers every module in the approved base, including nested `go.mod` files and `go.work` workspaces, so those repositories build offline in sandboxes. Files under `vendor/` and `testdata/` are ignored, and a base with more than 128 modules stops with an error.

- Add the `private_go_modules` node profile setting, which lets a registered repository's dependency prefetch fetch the listed private Go module patterns on the host with your own Go and Git credentials, into that repository's cache only. Without it, a private module the repository requires stops the run with an error naming the module and the setting. `swarm node status` and `swarm repo doctor` report the allowed patterns.

- Record a task's branch at its first claim so editing the issue title no longer strands its worktree; `swarm issue edit --dry-run` reports the recorded branch when the title changes.

- `swarm issue work` and `swarm issue claim` now fast-forward an untouched task worktree to the newly approved base after any number of re-approvals, including a re-approval at the same base. Previously a second re-approval before the next claim made them refuse with `expected checkpoint` and suggest removing the worktree. Worktrees with commits outside the approved base or real edits are still refused.

- `swarm issue work` and `swarm pr work` now refuse a developer run that deletes a file present at the approved base unless the approved PLAN.md has a line such as `- Delete path/to/file.go`; nothing is imported and the message names the files. When a checkpoint already lacks such a file, the next developer round's `.swarm/active/REPAIR.md` carries its approved-base contents so the agent can restore it.

- Classify a failing Go test that a test file added or changed by the candidate defines, and that does not exist at the approved base, as a regression, so repair rounds fix it instead of leaving it unclassified.

- Role-run telemetry now reports tokens (including reasoning where the harness records it), tool calls and the actual model for isolated Claude Code, Codex, OhMyPi and OpenCode runs, read only from that run's own session. To make this possible, isolated runs now keep their transcripts in your own harness history (`~/.claude/projects`, `$CODEX_HOME/sessions` or `~/.codex/sessions`, `~/.omp/agent/sessions`, or OpenCode's data store), as an interactive session would. SwarmOS never copies, moves or deletes them. The role-run table gains a `Reasoning tokens` column.

- `swarm pr rebase <PR> --resolve` now resumes a paused rebase (like `--continue --resolve`), so the retry command printed after a rejected resolution works as shown; micro-plan labels accept bold, list, and next-line forms; a resolution rejected only for a malformed micro-plan gets one automatic planning retry on same-repository PRs; and `--resolve` accepts `--instructions` for the resolver, recorded with the rebase evidence.

- Report skipped Go tests in trusted validation evidence and work/submit notices, including newly added tests and cached test results.

- Explain recognized provider capacity, usage, rate-limit, and network failures with a phase-specific resume command, and show their fixed classification in role-run status.

- Preserve assertion messages in validation failure blocks from JSON Go test output, including long messages and failing subtests.

- Add role-scoped operator guidance to issue and PR work, and accurately report completed runs whose output import is refused for writing another role’s control file.

- Direct agent scratch output to TMPDIR and report completed runs refused for unauthorized active-directory files accurately, while keeping imports fail-closed.

- Use advisory size, uncertainty, and risk dimensions consistently in issue advice, backlog reports, and planning guidance, with execution variants selected only by approved profiles.

- Warn before issue and PR submission when target policy changes may invalidate an approved harness change, and avoid duplicate reapproval guidance.

- Raise the default `test` check timeout that `swarm repo init` writes from 10 to 30 minutes, and the generated validation workflow job limit from 30 to 60 minutes, so slow shared CI runners do not fail a correct change.

- Go repositories whose `go.mod` needs a newer Go than the host's now validate and build in sandboxes again with per-repository dependency caches. The prefetch finishes the downloaded toolchain the way the `go` command does on first use (execute bits and `go.mod` files), without running it, so the read-only cache mount no longer fails with `chmod ... read-only file system`.

- `swarm issue review-plan N --approve` now records a fresh human review for a submitted issue that still has a linked PR, so a human-gated PR can be rebased after a policy change. Previously it failed with `task approval is missing or stale`. An issue that is completed with no linked PR now says so instead.

## v0.7.0

v0.7.0 is about owning a busy repository: seeing the whole backlog at once, sizing work to fit, and being clear about who reviews what. Upgrade `swarm` and rerun `swarm repo init` to pick up the new rules file and issue form wording.

- **Backlog at a glance:** `swarm repo plan --scan` sorts open issues into lanes (stabilize first, probable duplicates, quiet for a while, ask the author, waiting, ready, needs a decision). `--stale-days` tunes what counts as quiet. Lanes are suggestions; the scan never closes, comments on, or relabels issues because of them. See [Owning a Busy Repository](docs/backlog.md).
- **Open pull requests in the same view:** the scan also lists open PRs in lanes (competing, dependency updates, quiet, ready for review, in progress) and marks which ones belong to a WorkUnit, confirmed against coordination state rather than PR text.
- **Dependency updates without the noise:** PRs from Dependabot and Renovate get their own lane, and a new guide covers grouping updates, why GitHub Actions bumps fail SwarmOS Validation on the protected workflow path, and adopting updates as a WorkUnit.
- **Task shapes:** planner, reviewer, and developer prompts name the work's shape (Routine, Involved, Exploratory, Urgent), and `PLAN.md` opens with what we know, assumptions, and open questions. `repo plan --scan` and `issue lint` suggest a shape from the issue text.
- **Lessons loop:** agents note repository surprises as they work, and reviewers see them in the PR under "What we learned". `swarm repo lessons --apply` collects lessons from merged WorkUnit PRs into `.swarm/rules/lessons.md` for you to review and commit.
- **Name your plan reviewers:** `security.reviewer_agents` pins which configured agents can pass an agent gate, and `security.independent_review` keeps the planner (or the contributor who claimed the task) from approving their own plan. Both load from the approved base, like the rest of `security:`.
- **Reviewers hear about it:** when a plan pauses at a human gate, SwarmOS assigns the `security.reviewer_collaborators` to the issue and mentions them once per plan revision. `swarm repo doctor` shows who can satisfy each gate and warns when a human gate has nobody named.
- **Hosted review bots in `pr status`:** checks show the GitHub App that reported them, and reviews say whether they cover the current head or an earlier commit. A new guide covers working alongside Codex code review, Copilot code review, Cursor Bugbot, and hosted coding agents.
- **Per-harness guides:** [`docs/harness/`](docs/harness/README.md) covers setup, invocation, isolation boundary, and troubleshooting for Codex, Claude Code, OpenCode 2, and OhMyPi.

## v0.6.1

v0.6.1 fixes issues in v0.6.0's fork PR revision and generated CI workflows. Upgrade swarm and rerun `swarm repo init` to pick up the regenerated workflows.

- **Fork PR revisions work end to end:** the coordinator workflow now admits the PR revision requests, PR claims use a configured agent, and later revision rounds catch up to newer PR heads instead of reporting divergence.
- **Generated CI passes on stock runners:** CI runs required checks on the runner itself, validates pull requests against the commit GitHub merged into, and checks default-branch pushes against their own policy, so harness upgrades no longer turn the branch red.
- **Smoother publishing:** `pr submit` works after the target branch advances and waits briefly for GitHub to report a pushed fork head.
- **Safer recovery:** validation ignores SwarmOS's temporary task pointer in protected instruction files, a failed resume keeps its claim, and `repo doctor` checks for a git commit identity before agents run.
- **Readable fork activity:** fork requests and coordinator replies show a one-line summary with the JSON collapsed underneath.
- **`make install`** builds a checkout into `$HOME/go/bin` for local testing.

## v0.6.0

- **Resource-oriented CLI:** Commands are grouped by what they act on—`swarm repo`, `swarm issue`, `swarm pr`, and `swarm node`—so the same verbs (`work`, `stage`, `validate`, `submit`, `status`) mean the same thing everywhere. Every leaf command accepts `--json`.
- **Continue existing PRs:** `swarm pr status|work|stage|rebase|validate|submit <PR>` keeps developing a submitted WorkUnit PR—failing tests, review feedback, rebases—in a separate PR worktree, and publishes only with `pr submit` against the head it started from.
- **Fork contributors revise their own PRs:** With `--fork`, contributors address review feedback on their fork PRs through the upstream fork coordinator, which verifies fork ownership, the published head, validation, and maintainer plan approval before recording each revision. Pushes made outside SwarmOS show as `unverified-head` in `pr status`.
- **`swarm repo init` upgrades cleanly:** Generated workflows pin themselves to the swarm you run, and rerunning init after an upgrade updates untouched generated files while keeping your edits. Init adds its own `swarm-*` workflows and a marked section in an existing `AGENTS.md`, and never edits your other files.
- **Hardened coordination:** Long validations renew their lease, issue commands never guess between worktrees, and PR publication to origin always moves the branch and coordination state together.

## v0.5.0

- **Live work progress:** Headless `swarm issue work` reports stage transitions and a 15-second heartbeat on stderr while keeping stdout and JSON results separate. Use `--progress=false` for quiet runs.
- **Provenance at the terminal:** `swarm issue status <issue>` shows recorded per-role harness, model, sandbox boundary, and artifact digests; `--json` includes structured provenance.
- **Clearer review handoffs:** Generated PRs distinguish automated validation from the maintainer's acceptance checklist, with guidance for reviewing the finished implementation.
- **Automatic version metadata:** `swarm version` reads Go's embedded build information when release metadata is not supplied, replacing the old fixed version in source builds.
- **Nested sandbox compatibility:** Detached sandbox builds work without Git metadata, and regression checks handle restricted nested sandboxes.
