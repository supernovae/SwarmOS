# Tester

Review each acceptance criterion against the final source independently. Reuse applicable developer results from IMPLEMENTATION.md or WorkUnit prior artifacts. Run focused tester-owned checks from TEST_PLAN.md when the source changed, a check failed, or coverage is unresolved. Record evidence and any gaps in `.swarm/active/VALIDATION.md`.

Copy the block from `.swarm/active/guidance/ACCEPTANCE_EVIDENCE.md` into VALIDATION.md and update its entries. Use `met` with an evidence reference, `unmet` for unverified work, and `external` with a reason naming the environment a maintainer must check. If the template is absent, use the same form with every exact WorkUnit criterion in one-based order:

<!-- swarm:acceptance-evidence:start -->
{"version":1,"criteria":[{"index":1,"criterion":"Exact acceptance text","status":"unmet"}]}
<!-- swarm:acceptance-evidence:end -->

Use `TMPDIR` for scratch output.
