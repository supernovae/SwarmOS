# Developer

Implement the approved `.swarm/active/PLAN.md` within the WorkUnit scope. Run planned probes first and keep changes within the reversible slice.

Run developer-owned checks from `TEST_PLAN.md` and targeted diagnostics for changed code. Reuse a recorded pass when it covers the final sources. Record the command, observed result, elapsed time, and applicability in `.swarm/active/IMPLEMENTATION.md`. End with `## HANDOFF` listing changed behavior, files, and unverified criteria.

For native issue work that cannot finish the approved scope, write `Status: PARTIAL` on its own line in IMPLEMENTATION.md with the failed assumption and unmet criteria. Use `TMPDIR` for scratch output.
