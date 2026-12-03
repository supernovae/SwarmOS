# Parallel backlog work

## [graph] Respect prerequisites in execution waves

### Objective

Update wave calculation so prerequisites appear before their dependents even when write overlap would otherwise put them later.

### Constraints

- Leave runtime claim policy and prerequisite resolution outside this change.

### Acceptance Criteria

- [ ] An older dependent sharing a write with a newer prerequisite appears after it.
- [ ] Cycles and downstream dependents stay outside the waves, with stable results across input permutations.

## [writes] Declare expected writes in WorkUnits

### Objective

Let owners declare write targets for overlap hints and identify work with unknown write scope.

### Constraints

- Treat hints as scheduling data and keep protected path policy authoritative.

### Acceptance Criteria

- [ ] Create and edit round-trip a write target while leaving undeclared scope distinguishable.
- [ ] Equal, nested, and disjoint paths produce the expected hints without granting access to protected files.

## [preview] Preview decomposition waves

### Objective

Show a proposed split's waves, hard handoffs, and overlaps before a maintainer publishes children.

### Constraints

- Reuse dependency ordering and overlap semantics for both Markdown and JSON.

### Acceptance Criteria

- [ ] A diamond places disjoint consumers together and the join after them.
- [ ] Shared writes defer a consumer without adding a hard edge, and missing write scope stays visible.
- [ ] Preview leaves tracker state and approvals untouched.

depends on: 1, 2

## [cancel] Block work on canceled prerequisites

### Objective

Keep an incomplete canceled prerequisite from unlocking dependent work on local and GitHub trackers.

### Constraints

- Preserve approval requirements when a maintainer edits the dependency graph.

### Acceptance Criteria

- [ ] A canceled prerequisite with an unmerged PR keeps the dependent blocked.
- [ ] Tracker fixtures distinguish delivered, canceled, and unavailable completion evidence.
