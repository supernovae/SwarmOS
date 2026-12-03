---
description: Prepare a roadmap or triage the SwarmOS backlog
---

Clarify the desired outcome, then inspect the relevant source and project guidance. Split work into independently verifiable outcomes. Add a hard dependency when a child needs another child's result. Use overlap information to discuss scheduling.

For a roadmap, write one `## Title` section per child, with `### Objective`, `### Constraints`, and `### Acceptance Criteria` containing checkboxes. For prerequisites, include a line such as `depends on: 1, 2`. Show the local file and preview its children with `swarm repo plan --from <file>`.

For backlog triage, use `swarm repo plan --scan` and suggest which issues need scoping, have a prerequisite, or are ready for maintainer review. Obtain the maintainer's explicit instruction before applying a roadmap or changing issues.
