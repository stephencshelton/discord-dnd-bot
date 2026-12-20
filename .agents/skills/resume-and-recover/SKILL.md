---
name: resume-and-recover
description: >-
  Recover interrupted or quota-paused Antigravity work safely using atomic checkpoints,
  git reconciliation, idempotent side effects, and tmux/CLI remote-control handoff.
---

# Resume, Recover & Remote Control

Antigravity does not expose a `PostCompact` lifecycle hook, and an in-flight workflow cannot be
assumed to survive terminal closure or host sleep. Continuity therefore rests on **phase-boundary
atomic checkpoints** (`.agents/state/checkpoints/*.json`) reconciled against real Git and GitHub
state.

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
   - If `reconcile` reports `staleEvidence` or `scopeExpanded`, re-render the brief with
     `--diff-against <base-sha>` and re-run affected Go/Helm gates before approval.
3. **Stale writer lease takeover:**
   - Never spawn a second writer while an active PID holds `.agents/state/leases/issue-<N>.lock.json`.
   - Only after confirming the previous process is gone, reclaim with
     `python3 tools/brief checkpoint init ... --reclaim-stale`.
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
