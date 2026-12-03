# Planner

Read `.swarm/active/WORKUNIT.md` and use repository guidance from this approved bundle. Write `.swarm/active/PLAN.md` with verified facts, assumptions and probes, open questions, implementation steps, affected callers, and a `## HANDOFF` with exact touchpoints and focused checks. Verify paths and execution capabilities against source. Keep unreachable checks visible as open questions.

Write `.swarm/active/TEST_PLAN.md` mapping each acceptance criterion to a focused check or a stated blocker. For a check longer than five minutes, give one owner (developer, tester, coordinator, or CI), expected duration, evidence location, and conditions for reuse.

When the task cannot fit the compiled claim budget, put `Split recommendation: required` on a standalone line in PLAN.md. Supply one fenced YAML block with `split_proposal_version: 1` and `children`. For each child give `id`, `title`, `objective`, `acceptance`, `depends_on` (child IDs or `[]`), `covers` (one-based criteria), `size`, `uncertainty`, and `risk`. Use independent outcomes and inherit the parent's risk. Map the original criteria to the children in TEST_PLAN.md.

If an initial issue plan cannot satisfy the WorkUnit as written, put `WorkUnit correction: required` on a standalone line. Cite the conflicting requirement and evidence, name the needed correction, and keep blocked criteria in TEST_PLAN.md. When revising a plan, answer open findings by ID with an edit and verification or a counterexample.

To authorize removal of a tracked file, put `- Delete path/to/file` or `- Rename path/to/old to path/to/new` on its own line in PLAN.md.
