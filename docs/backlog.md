# Owning a Busy Repository

A popular project collects issues faster than anyone can read them. After a while the tracker turns into one long list where a typo fix, an open design question, a live regression, and a duplicate from last year all look alike. Maintainers spend their evenings sorting, and contributors give up trying to find something they can actually finish.

SwarmOS can't make a backlog smaller, but it can make it legible. One scan sorts open issues into a few **lanes** by what you should do next, suggests **size, uncertainty, and risk dimensions** for each one so you can tell quick fixes from research projects, and points out likely duplicates and issues nobody has touched in months. The same scan covers open pull requests, and a second command turns what agents learned in merged work into notes for the next contributor. You make every decision; SwarmOS never closes, comments on, or relabels anything on its own.

```mermaid
flowchart LR
    Pile["Open issues"] --> Scan["swarm repo plan --scan"]
    Scan --> Lanes["Lanes: stabilize, duplicates,<br/>quiet, ask the author,<br/>waiting, ready, decide"]
    Lanes --> You["You decide:<br/>approve, close, or ask"]
    You --> Agents["Agents work<br/>Ready issues"]
```

---

## 1. Take a first look

Run a scan from your repository checkout. Without `--apply` it only reads:

```bash
swarm repo plan --scan
```

At the top of the report is **Backlog at a Glance**, one row per lane:

| Lane | What lands here | What to do |
| :--- | :--- | :--- |
| **Stabilize first** | Issues that read like users are affected right now (crashes, regressions, outages, vulnerabilities) | Approve a minimal mitigation and file the root cause separately |
| **Probably duplicates** | Issues that share most of their wording with an older open issue | Compare the two, then close one or merge the details by hand |
| **Quiet for a while** | No activity for 90 days (change with `--stale-days`, or `--stale-days 0` to turn off) | Ask whether it still matters, or close it |
| **Ask the author** | Raw issues missing an Objective, Constraints, or Acceptance Criteria | Let `--normalize` draft them, then ask the author to confirm |
| **Waiting on something** | Waiting for verified prerequisite completion or permission to touch protected paths | Check the reported reason and resolve the prerequisite or update and reapprove the WorkUnit |
| **Ready for agents** | Approved WorkUnits | Nothing; contributors pick these up with `swarm issue work --next` |
| **Needs a maintainer decision** | Valid drafts awaiting your approval | Batch small, known fixes; read unknown solutions first |

Each issue appears in exactly one lane, the first that applies, so the most pressing issues surface first. Expand a lane to see its issues, each with a short note on why it is there. The full table of every open issue follows.

> [!TIP]
> Save the whole report with `--export backlog.yaml` (or `.json`). It includes every issue's lane, suggested dimensions, signals, and suggested WorkUnit, which is handy for a spreadsheet or a weekly triage meeting.

## 2. Read the dimensions

Every issue gets advisory suggestions for `size` (`small` or `multi_area`), `uncertainty` (`known` or `unknown`), and `risk` (`standard`, `sensitive`, or `urgent`). The report lists the signals behind them, with overlap and dependency information labeled as scope notes. The urgent lane uses suggested `risk=urgent` so work affecting users now comes first.

Only maintainer-set dimensions on approved WorkUnits select an execution profile. Suggestions help triage without changing recorded dimensions or policy. See [Matching the plan to the work](WORKFLOWS.md#matching-the-plan-to-the-work).

## 3. Apply what you agree with

For one report with requirements you have already prepared, follow [individual issue conversion](WORKFLOWS.md#convert-one-intake-issue). `issue convert` takes explicit fields and previews a single change; the bulk normalization below drafts suggested fields across the backlog. Review the suggested requirements before approving each task.

When the report looks right, sync the triage labels and turn raw issues into WorkUnit drafts:

```bash
swarm repo plan --scan --apply --normalize
```

- Labels are only added when an issue doesn't already have them, so re-running the scan doesn't make every issue look freshly active.
- `--normalize` rewrites a raw issue into structured WorkUnit sections and keeps the reporter's original text below them, under **Original Report**. Issues with suggested `uncertainty=unknown` get a `human` plan gate so you see the plan before any code is written. Suggested `risk=urgent` takes precedence and gets at least an `agent` gate.
- Nothing is approved unless you also pass `--ready` or run `swarm issue approve <N>`.

To share the report with your team, post it to a tracking issue:

```bash
swarm repo plan --scan --apply --publish-issue 1
```

Long reports are trimmed to fit in one GitHub comment. The lanes always come first, and the trimmed comment says where to find the full list.

## 4. Open pull requests

Below the issue lanes, the scan lists **Open Pull Requests** in lanes of their own:

| Lane | What lands here | What to do |
| :--- | :--- | :--- |
| **Competing PRs** | Two or more open PRs that close the same issue | Pick one to continue and close the rest |
| **Dependency updates** | PRs opened by Dependabot or Renovate | Merge the ones that pass, or adopt them as one WorkUnit (see [section 5](#5-dependency-updates-without-the-noise)) |
| **Quiet PRs** | No activity for `--stale-days` | Ask the author whether to continue, or close it |
| **Ready for review** | Out of draft | Review it |
| **In progress** | Drafts | Nothing yet |

Each PR shows whether it belongs to a WorkUnit. SwarmOS only says so when the issue's coordination state records that exact PR, so a PR body that says "Closes #12" is shown as a mention, not a link. PRs from outside SwarmOS show up too, so you get one view of everything waiting on you. The scan only reads pull requests.

## 5. Dependency updates without the noise

Dependabot is great at noticing that something is out of date, and less great at knowing when to bother you. Left alone, it opens a PR per package per week, each one red or green for its own reasons, and they pile up until someone closes them all and does the upgrade by hand. A little configuration plus the scan turns that stream into a few owned pieces of work.

### Group the updates

Ask Dependabot for fewer, larger PRs. This `.github/dependabot.yml` sends one weekly PR for all GitHub Actions bumps and one for Go minor and patch updates, and keeps each major Go upgrade in its own PR because those are the ones most likely to need code changes:

```yaml
version: 2
updates:
  - package-ecosystem: "github-actions"
    directory: "/"
    schedule:
      interval: "weekly"
    labels: ["dependencies", "ci"]
    groups:
      actions:
        patterns: ["*"]

  - package-ecosystem: "gomod"
    directory: "/"
    schedule:
      interval: "weekly"
    open-pull-requests-limit: 5
    labels: ["dependencies"]
    groups:
      go-minor-and-patch:
        update-types: ["minor", "patch"]
```

Swap `gomod` for your ecosystems (`npm`, `pip`, `cargo`, and so on). See GitHub's [Dependabot options reference](https://docs.github.com/en/code-security/dependabot/working-with-dependabot/dependabot-options-reference) for everything else you can tune.

### See them in one place

`swarm repo plan --scan` puts every PR opened by `dependabot[bot]` or `renovate[bot]` in the **Dependency updates** lane, so they don't crowd out PRs from people. SwarmOS recognizes them by the author GitHub records, and it never copies a dependency PR's body into the report or into an agent's prompt. That text carries upstream release notes, which are written by package authors, not by you.

### Why GitHub Actions bumps fail SwarmOS Validation

An Actions update edits `.github/workflows/**`, which `.swarm/validation/required-checks.yaml` lists under `protected_paths`. SwarmOS CI enforces those paths on Dependabot PRs. Maintainers can bring the reviewed updates into CI in either of two ways.

1. **Open a direct maintainer PR.** Verify the new pins against the upstream releases and apply them on a branch in the repository. Link the Dependabot PRs for context. SwarmOS CI lists protected-path changes on same-repository maintainer PRs and runs the applicable trusted checks. Dependabot normally closes its matching PRs once the updates land.
2. **Adopt it as a WorkUnit** with `allow_harness_changes: true`, as described below. Approving that WorkUnit is your explicit sign-off for touching workflows.

### Adopt updates as a WorkUnit

When an update needs code changes (a major version, a deprecated API, a test that broke), or you'd rather land a batch as one reviewed change, turn it into a WorkUnit and let an agent own it:

```bash
swarm issue create \
  --title "Upgrade GitHub Actions: checkout 4 to 7, setup-go 5 to 7" \
  --objective "Apply the pending Dependabot updates for GitHub Actions and keep CI green" \
  --constraint "Pin every action to a full commit SHA with a version comment" \
  --acceptance "All workflows use the new major versions" \
  --acceptance "SwarmOS Validation and the existing CI checks pass"
```

For an update that touches `.github/workflows/**` or `.swarm/`, edit the new issue's WorkUnit to set `allow_harness_changes: true`, then run `swarm issue approve <N>`. The agent works in its own worktree, validates against the approved base, and opens one Draft PR. Once that merges, Dependabot normally closes its own PRs for the same updates, because the dependencies are already current.

> [!NOTE]
> Contributors working through `--fork` can't change `.github/workflows/**` or `.swarm/**`, even with `allow_harness_changes: true`. Workflow updates need a worker with access to the upstream repository.

## 6. Let the repo remember what it learned

Agents hit the same surprises people do: a test that needs a service running, a package with a misleading name, a script that only works from the repo root. When that happens, the agent writes a one-line note in `.swarm/active/LESSONS.md`, and SwarmOS adds it to the PR's implementation summary under **What we learned**. Reviewers see it next to the change.

Once that work is merged, collect the lessons:

```bash
# See what agents learned in the last 50 merged PRs
swarm repo lessons

# Append the new ones to .swarm/rules/lessons.md, then review and commit
swarm repo lessons --apply
git diff .swarm/rules/lessons.md
```

`swarm repo lessons` collects lessons from merged PRs whose WorkUnit link is recorded in coordination state. It skips lessons the file already contains. Review and commit additions from `--apply` through your usual Git workflow.

### Review an existing lesson

Use `swarm repo review-lesson` when a change in the repository makes a lesson worth revisiting. Save the relevant retrospective with `swarm repo weekly-report --week YYYY-MM-DD --json`, using the Monday that starts the evidence window. In a JSON request file, provide these fields.

| Field | What to enter |
| --- | --- |
| `owner`, `base`, `rationale` | The maintainer responsible for the review, the full commit ID containing the lesson, and the reason for the decision. |
| `line`, `text` | The one-based line number at that commit and the exact line, including its Markdown bullet marker. |
| `decision`, `replacement` | Choose `keep`, `narrow`, `replace`, or `retire`. For `narrow` and `replace`, provide the new single-line bullet body. |
| `retrospective`, `outcomes` | Embed the saved report as a JSON object. For each cited outcome, give its listed `kind` (`issue` or `pr`), `number`, `position` (`support` or `challenge`), and a `note` explaining its relevance. |
| `sources` | For each Git citation, provide the full `commit` ID, repository-relative `path`, one-based `line`, `position`, and `note`. Changing a lesson requires a source citation. |
| `evidence_gap` | Explain any missing evidence. Supply this field when you have no outcome citation. |

For example, a change that adds labelled parent issues can support narrowing a lesson about personal accounts. Cite the exact committed source that documents the change and record any unresolved sandbox or browser questions in the evidence gap.

Save the request outside the checkout. These commands assume `review_dir` names the directory containing `request.json`. Inspect the proposal's citations, limitations, and patch before rechecking it.

```bash
swarm repo review-lesson --request "$review_dir/request.json" > "$review_dir/proposal.json"
swarm repo review-lesson --check "$review_dir/proposal.json" > "$review_dir/lesson.patch"
```

For scripts, preview emits the same proposal JSON with or without `--json`. Add `--json` to `--check` to receive the rechecked proposal as JSON with the regenerated diff in its `patch` field.

After a successful recheck, inspect the regenerated patch before applying it. A keep or already-present result has an empty patch. If the proposal is stale, review the current policy and prepare a fresh request.

```bash
git apply --index "$review_dir/lesson.patch"
git diff --cached -- .swarm/rules/lessons.md
```

Commit and merge the change through normal review. New claims load lessons from their approved base, and moving to a changed policy tree uses the normal approval process. To check what a fresh claim received, use its approved commit ID in `git show "$approved_base:.swarm/rules/lessons.md"` and find the effective lesson in `.swarm/active/SYSTEM_PROMPT.md` in the claim worktree.

## 7. Keep it calm

A short routine keeps the backlog from piling up again:

1. **Weekly**: run the scan, clear **Stabilize first** and **Competing PRs**, merge or adopt **Dependency updates**, and close or merge anything in **Probably duplicates**.
2. **Monthly**: walk **Quiet for a while** and **Quiet PRs**, and ask authors whether those still matter.
3. **After a release**: run `swarm repo lessons --apply` and commit what's worth keeping.

## For contributors

You don't need to understand the whole backlog to help:

1. Pick an issue from **Ready for agents**, ideally a small, known fix, or let `swarm issue work --next` choose for you.
2. Your agent reads `.swarm/rules/lessons.md` first, so it starts out knowing what tripped up the contributors before you. Its `PLAN.md` opens with what it found in the code. If the task turns out bigger than it looked, the plan says so and suggests a split instead of quietly growing.
3. If you spot a duplicate or an issue that no longer applies, mention it on the issue. A maintainer will take care of it.

## Related Guides

- **[Day in the Life of a Repo Admin (`docs/ADMIN_GUIDE.md`)](ADMIN_GUIDE.md)**: the daily maintainer playbook
- **[Workflows & Review Gates (`docs/WORKFLOWS.md`)](WORKFLOWS.md)**: role prompts, plan gates, and dimensions and profiles
- **[Developer & Worker Guide (`docs/developer.md`)](developer.md)**: everyday commands for contributors
