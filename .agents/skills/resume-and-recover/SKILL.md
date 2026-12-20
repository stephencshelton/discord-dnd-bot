---
name: resume-and-recover
description: >-
  Recover interrupted or quota-paused Antigravity work safely using atomic checkpoints,
  git reconciliation, idempotent side effects, and tmux/CLI remote-control handoff.
---

# Resume, Recover & Remote Control

Antigravity does not expose a `PostCompact` lifecycle hook, and an in-flight workflow cannot be
assumed to survive terminal closure or host sleep. Continuity therefore rests on **phase-boundary
atomic checkpoints** shared across all worktrees under
`<git-common-dir>/discord-dnd-bot-agents/checkpoints/*.json` and reconciled against real Git and
GitHub state.

## 1. Recovery Procedure After Compaction, Crash, or Disconnect

1. **Inspect checkpoints and live Git state:**
   ```bash
   python3 tools/brief checkpoint list
   python3 tools/brief reconcile --assignment <id>
   git status -sb && git log -n 3 --oneline
   ```
2. **Adopt existing artifacts before acting:**
   - Check `sideEffects` in `python3 tools/brief checkpoint show --assignment <id>` and `gh pr list`
     before creating a PR, posting a comment, or committing. Record every external effect with
     `python3 tools/brief checkpoint record-effect --assignment <id> --key <key> --detail "<detail>"`.
   - If `reconcile` reports `staleEvidence` or `scopeExpanded`, accept the expanded scope explicitly
     with `python3 tools/brief checkpoint update --assignment <id> --paths <paths...> --accept-scope`
     (which preserves recorded `sideEffects` and `evidence`), re-render the brief with
     `--diff-against <base-sha>`, and re-run affected Go/Helm gates before approval.
3. **Stale writer lease takeover (no PID heuristic):**
   - Writer leases live in shared `<git-common-dir>/discord-dnd-bot-agents/leases/issue-<N>.lock.json`
     so every worktree of the repository sees the same lease. Never rely on local PID heuristics
     (PIDs are not portable across containers, restarts, or hosts) and never spawn a second writer
     while a lease is held.
   - Only after confirming the prior assignment is genuinely abandoned, take over explicitly with:
     ```bash
     python3 tools/brief checkpoint init ... --reclaim-stale <old-assignment-id>
     ```
     This atomically transfers the lease, marks `<old-assignment-id>` as `reclaimed`, and preserves
     its recorded `sideEffects` and `evidence` in the new checkpoint.
4. **Blocked or quota-exhausted work:**
   - Park with `python3 tools/brief checkpoint block --assignment <id> --reason "<concrete blocker>" [--quota]`.
   - Never enable paid API overages or silent provider fallback.
   - Move to the next independent, authorized issue if one exists; otherwise stop cleanly.

## 2. Persistent Terminal & Remote-Control Continuity via `tmux`

- Run the single shared Project Manager terminal session inside `tmux` so disconnects or editor
  restarts do not drop the active session:
  ```bash
  tmux new -As agy-pm
  agy --agent project-manager --remote-control
  ```
- Re-attach from any local terminal with `tmux attach -t agy-pm`, or connect via the remote-control
  session link when using the local Antigravity CLI (`agy`) where available.
- After any host restart, re-open `tmux`, run `python3 tools/brief checkpoint list` and
  `python3 tools/brief reconcile --assignment <id>`, and resume from the last verified phase
  boundary.
