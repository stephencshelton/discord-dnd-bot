---
name: independent-verification
description: >-
  Independent acceptance testing, targeted isolated mutation in a detached temp
  worktree, boundary checks, test-integrity review, and escaped-defect follow-through
  for discord-dnd-bot.
---

# Independent Verification & Feedback Loop

A green author-written test suite does not by itself prove a behavior change is safe for a live
table. Use the cheapest discriminating check that separates a correct implementation from the most
plausible wrong one.

## 1. Before implementation: Acceptance Contract

Write a concise acceptance contract in the issue or checkpoint naming:
- Observable outcome and canonical source of truth (`AGENTS.md`, design docs).
- Invariants that must remain true (e.g., Discord 3s/15m response windows, per-user audio track
  separation, bounded checkpoint memory, append-only idempotent migrations, pure-logic tests)
  and what may legitimately vary.
- **Most plausible wrong implementation** that could pass existing tests (e.g., cross-user track
  summing, dropped silence gap, bare 15s `interactionTimeout` on a slow handler, mid-line
  Markdown split, non-idempotent queue retry) and how the check distinguishes it.

## 2. Independent Verification Techniques

- **Independent expected results:** Compute expected outputs from first principles (RTP frame math,
  Discord character/embed bounds, S3 chunk key layout, queue state transitions) rather than calling
  the production helper to compute its own expected output.
- **Targeted isolated mutation:** Create a detached temporary worktree (`git worktree add --detach
  /tmp/verify-mut-discord-dnd-bot <target-sha>`), plant one plausible bug, and verify that
  `CGO_ENABLED=1 go test -race ./...` (or the targeted package test) fails for the intended
  behavioral assertion — proving the test catches that planted fault (not complete correctness).
  A compile error, timeout, or unrelated crash is inconclusive. Always restore the mutated worktree
  to a clean state (`git -C /tmp/verify-mut-discord-dnd-bot checkout -- .` and remove any untracked
  scratch files) before removing it cleanly (`git worktree remove /tmp/verify-mut-discord-dnd-bot`),
  leaving the target branch untouched.
- **Perturbation and boundaries:** Test boundary lengths, empty/silent inputs, multi-speaker
  overlap, RTP wraparound, and concurrent callers under `-race`.
- **Test-integrity review:** Whenever `*_test.go`, `.golangci.yml`, `workflow/routes.json`, or
  `.github/workflows/**` change, explicitly audit for removed assertions, weakened linter/CI rules,
  `continue-on-error` bypasses, unpinned action SHAs, or hidden dependencies on live services.

## 3. Revision Preflight (Reviewers & Verifiers)

Before forming a verdict, run:
```bash
python3 tools/brief reconcile --assignment <id> --head <expected-sha> --strict
```
Fail preflight immediately if `HEAD`, uncommitted `dirtyDiffHash`, or changed-file scope disagrees
with the handoff. Never issue an approval against a stale revision.

## 4. When a Defect Escapes

1. Reproduce it from the exact log line (`correlation_id`, `duration_ms`, `source`) and identify
   the earliest missed layer (requirement, oracle, fixture, environment, review rule).
2. Add the smallest durable pure-Go unit regression or invariant at that layer.
3. Prove the protection fails on the bad revision (or faithful isolated fault) and passes on the
   fix; save command and output.
4. Check adjacent code for the same failure mechanism without inventing unrelated backlog items.
5. Report recurring failure classes and whether prior protections fired at the next handoff.
