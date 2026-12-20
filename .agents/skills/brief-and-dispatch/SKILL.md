---
name: brief-and-dispatch
description: >-
  Deterministically assemble role briefs, receipts, and exclusive writer leases
  using tools/brief before delegating any discord-dnd-bot task.
---

# Brief and Dispatch

Never assemble engineering rules from memory. Before dispatching an engineer, architect,
reviewer, verifier, or researcher, generate their brief with `python3 tools/brief` so actual
policy text, canonical doc excerpts (`AGENTS.md`, `docs/design-speaker-attribution.md`),
required Go/Helm gates, and current working state are delivered inline at the worker boundary.

## Procedure

1. **Check active state and leases:**
   ```bash
   python3 tools/brief checkpoint list
   ```
2. **Initialize or reconcile the assignment checkpoint (one writer per issue):**
   ```bash
   python3 tools/brief checkpoint init \
     --assignment issue-<N> \
     --issue <N> \
     --role engineer \
     --phase plan \
     --base <base-sha> \
     --area <area> \
     --paths <planned-paths...> \
     --objective "<short goal>" \
     --acceptance "<observable acceptance contract>" \
     --next-action "<next step>"
   ```
   If another assignment already holds the shared lease under `<git-common-dir>/discord-dnd-bot-agents/leases/`, `checkpoint init` exits 2 — do not launch a second writer (only take over an abandoned lease explicitly via `--reclaim-stale <old-assignment-id>`).
3. **Render the worker brief and receipt:**
   ```bash
   python3 tools/brief render \
     --issue <N> \
     --role <engineer|architect|reviewer|verifier|researcher> \
     --phase <plan|implement|verify|review|investigate|handoff> \
     --base <base-sha> \
     --assignment issue-<N> \
     --delivery-method <subagent|workflow|cli> \
     --receipt .agents/state/receipts/issue-<N>-<role>-<phase>.json
   ```
   - Pass `--verifier-seed <seed>` **only** for `--role verifier` (the CLI refuses it for engineers).
   - After edits begin, add `--diff-against <base-sha>` so routes cover `plannedPaths ∪ actualPaths`.
4. **Deliver the rendered text verbatim** as the worker's initial prompt (a filename alone does not satisfy the delivery contract).
5. **Explain or audit selection at any time:**
   ```bash
   python3 tools/brief explain --assignment issue-<N>
   python3 tools/brief reconcile --assignment issue-<N> --strict
   ```
6. **Skip heavyweight orchestration for trivial changes:** a docs-only edit skips Go test suites and does not need multi-stage orchestration.
