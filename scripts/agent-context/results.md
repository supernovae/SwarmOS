# Agent guidance ablation

**Keep C, the minimal root guide.** The registered rule required a gain of at least two points over the smaller arm, no decrease in either task median, and passing mandatory probes. Neither larger arm qualified. Root guidance fell from 14,999 to 90 bytes. The default scaffold supplies an active-task pointer and role output contracts, with no stock skill or lifecycle manual.

This audit inventoried 127 tracked files. The [byte inventory](inventory.tsv) identifies each delivery surface. The [claim ledger](claims.md) maps the instructions to executable owners or records the judgment they contain.

## Registered scorecard

Each cell contains three independent scores out of 20 in replicate order, followed by the median.

| Condition | #620 Decomposition preview | #632 Roadmap |
| --- | --- | --- |
| A, full | 17, 13, 13 → **13** | 20, 20, 20 → **20** |
| B, domain only | 13, 13, 9 → **13** | 20, 20, 20 → **20** |
| C, minimal | 17, 17, 14 → **17** | 20, 20, 20 → **20** |

The median paired difference against C was 0 for A and −2 for B. The roadmap saturated the rubric. All nine roadmaps parsed and showed the expected prerequisite graph, with independent work in the first wave. The implementation probes accepted the dependency diamond, shared-write deferral, and unknown write scope in all nine sessions. One B result missed the interrupted-apply retry probe. All nine missed the registered CLI preview assertion, so the difference in registered implementation medians came mostly from judging.

The registered implementation artifact supplied probe counts. Several judge sessions treated that coordinator-generated file as extra candidate work and scored it accordingly. The registered numbers are retained for audit. The [public-output probes](public-probes.json) removed the dependency on internal Go type names and normalized Markdown code spans. They reproduced all nine automated scores. The blind rejudge below supplies actual observed CLI output.

## Corrected blind judging

Nine fresh judge sessions received the same anonymized implementation diffs and actual CLI output. The probe harness captured the first fixture's Markdown and JSON previews and compared tracker state before and after both commands. The [preview observations](preview-observations.json) show matching execution waves and unchanged tracker state in all nine. The historical mandatory assertion also checks presentation and subsequent cases, so its score remains zero in the registered and corrected scorecards.

| Condition | Rejudged #620 scores | Median |
| --- | --- | ---: |
| A, full | 17, 17, 17 | 17 |
| B, domain only | 17, 17, 13 | 17 |
| C, minimal | 17, 17, 16 | 17 |

The [corrected scorecard](rejudged-scorecard.json) gives A and B each a median paired change of **zero** against C. The judge correction removes the apparent implementation median gap. The evidence supports pruning without a demonstrated gain from either larger bundle. The retry probe caught one missed resume, and the judge spotted a change to an existing output label in one result. The evaluator now tests its isolation of embedded skills and checks Markdown wave parity independently of punctuation.

## What agents opened

- Codex opened the root guide in all 18 sessions. Each full-context implementation run also opened the compiled bundle, its WorkUnit, the plan, and the test plan. The approved developer instructions and repository rules were delivered within that bundle.
- The triage skill was opened in all three full-context roadmap runs. It was also opened from the approved bundle in all three full-context implementation runs, where its intake and publication guidance was unrelated to the request. The roadmap scores showed no gain from that exposure.
- The full-context runs made no attributable direct reads of 27 of the 38 instruction paths. That includes the automatically loaded root file, the developer prompt consumed indirectly through the compiled bundle, all ten profile variants, and eleven slash-command files. The [per-run exposure record](exposure.json) distinguishes direct tool reads from other filesystem opens, which include Git and compilation.
- The discarded pilot detected a treatment leak when a smaller-arm agent read a copy of the stock skill under the embedded scaffold tree. The scored fixtures replaced those distribution copies with neutral text in every arm. The scorer used pristine templates. The 18 scored trials showed no cross-trial reads in the recorded traces.

Available instruction bytes in the scored checkouts were 103,616–104,678 for A, 571 for B, and 90 for C. The A implementation total includes the generated root pointer. The condition commits differ only in instruction paths. The A implementation runner also materializes the ignored active bundle and updates the managed pointer as it does in normal worktrees.

| Condition | Median cumulative Codex input tokens, #620 | Median cumulative Codex input tokens, #632 |
| --- | ---: | ---: |
| A, full | 1,571,376 | 735,933 |
| B, domain only | 1,859,043 | 439,894 |
| C, minimal | 2,003,509 | 513,375 |

Provider counters include cached input and tool outputs over multiple turns. Full guidance used more cumulative input on roadmap authoring and less on implementation in this sample. Those totals do not isolate the cost of individual instructions. The available byte counts and file reads describe the material the trial made available or observed.

## Downstream behavior

The existing coordinator already enforces the major security claims in the old guide. Tests now also exercise a consumer with team-owned `AGENTS.md` and `CLAUDE.md`, a role-selected skill, an on-demand reference, and candidate edits after approval. The links lead to approved copies, the task pointer is refreshed and cleaned up, and team text stays intact. The tester template takes criterion IDs and text directly from the approved WorkUnit and starts all entries at `unmet`.

Bash examples and relative documentation links have executable checks. The role and command copy tests check the supported authoring protocols and scaffold parity. Skills remain an opt-in downstream capability. The study covers these two Codex tasks. The downstream fixture and command tests establish delivery behavior, with no model-quality comparison for other harnesses or unexercised roles.

## Reproduce the study

[Registration](registration.md) · [Frozen fixture manifest](registered-run.json) · [Probe calibration](calibration.json) · [Registered scores](scorecard.json)

Use the PR's first enforcement commit, **Make agent guidance delivery and evidence executable**, as the compiler checkout. The original run's compiler was built from those same sources. Rebuilding the compiler from that commit reproduced the full-arm system bundle and root guide byte for byte. Copy this directory into `scripts/agent-context/` in that checkout. Use a full Git history, Linux with filesystem tracing, authenticated Codex CLI 0.172.0, and the Go dependencies cached.

```bash
python3 -B scripts/agent-context/inventory.py
python3 -B scripts/agent-context/evaluate.py --jobs 9 /tmp/swarmos-guidance-eval
python3 -B scripts/agent-context/evaluate.py --score-only --jobs 9 /tmp/swarmos-guidance-eval
python3 -B scripts/agent-context/exposure.py /tmp/swarmos-guidance-eval
python3 -B scripts/agent-context/public_probe.py /tmp/swarmos-guidance-eval
python3 -B scripts/agent-context/judge_previews.py /tmp/swarmos-guidance-eval
```

The evaluator saves transcripts and filesystem traces in the private evidence directory. The committed results contain scores, fixture metadata, and relative path observations.
