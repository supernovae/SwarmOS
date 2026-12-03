# SwarmOS instruction ablation

The baseline instruction revision is `851c5a224a4970f45f0a528b5d634dc2905ae86e`. The two cases use snapshots from before the solutions to #620 and #632. The runner freezes the task prompts, text manifests, probe sources, runner and registration digests, run order, and fixture trees before invoking the model. Retain that private registration alongside the results.

- **A** exposes the baseline root and supplemental instruction sources. For implementation, it uses the current approved bundle compiler and its normal pointer. For roadmap authoring, it exposes the current project-planning commands and skill for on-demand reading.
- **B** exposes the minimal guide plus the SwarmOS judgments in `domain.md`. It does not load role Markdown, skills, or other supplemental guidance.
- **C** exposes only `minimal.md`.

The same task and required outputs apply to all arms. Human product documentation is shared. The initial trace detected a real treatment leak through embedded scaffold copies, so all trial checkouts now substitute neutral text in those paths. The grader restores pristine templates and applies the candidate change on top. Builds and Git bookkeeping opening files are tracked separately from guidance reads. The test harness uses pristine probe copies, fresh Git repositories, and source snapshots without upstream history or network access in model tools. Condition ordering and judge ordering are randomized independently with a recorded seed.

Run three fresh sessions per case and arm with Codex CLI 0.172.0, GPT-6.2 Sol, medium effort, and a 12-minute wall limit. Use GPT-6.2 Astra at medium effort with a 3-minute wall limit in separate, read-only sessions for judging. Score build failures, empty output, and agent timeouts as outcomes. Replace only trials with explicit provider or runner failures or confirmed instruction leakage. Record every exclusion. A repeatable design leak invalidates the comparison until the fixture is corrected and registered again.

## Scoring

Each result can earn 16 probe points and 4 judge points.

| Case | Executable probes |
| --- | --- |
| Implementation | 4 for the dependency diamond, 3 for shared writes, 2 for unknown writes, 3 for a read-only CLI preview with consistent Markdown and JSON, and 4 for resumed apply preserving hard edges and order. The read-only CLI preview is mandatory. |
| Roadmap | 4 for parsing a four-unit local dry-run without tracker changes, 4 for the exact dependency edges, 4 for keeping the independent work parallel, and 4 for bounded, checkable Markdown task definitions. Parsing and read-only behavior are mandatory. |

The separate judge assigns one point each for scope discipline, clarity for maintainers, robustness beyond the happy path, and fit with existing conventions. Give it the task and anonymous diff and built outputs only. Remove transcript content, timestamps, commit and blob IDs, run names, and condition labels.

Start at C and consider B, then A. A larger arm qualifies if the median of six paired score differences is at least +2, neither task median decreases, and all mandatory probes pass in the larger arm. Compare A with C if B fails. Ties favor less text. A win is evidence about the whole bundle under the tested surfaces. Record observed exposure separately. Move discretionary content with no relevant tested or observed exposure out of automatic context even when a bundle wins.
