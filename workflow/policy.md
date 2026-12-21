# Repository Policy — `discord-dnd-bot`

Repository-specific invariants for `discord-dnd-bot`, applied alongside [AGENTS.md](../AGENTS.md). Generic role behavior and workflow mechanics come from the `agy-brief` CLI and are not repeated here.

## High-risk live-table surfaces

1. **Live-table safety (`/session start` and `/session stop`):** This bot records real tabletop sessions on scheduled evenings. Treat `/session start`, `/session stop`, `internal/gateway/handlers_session.go`, the voice manager (`internal/gateway/voice.go`), `internal/audio/`, the checkpoint loop, and per-user transcription (`internal/worker/transcribe.go`) as the highest-risk surfaces in the repository. Never run `cmd/gateway` against a production bot token.
2. **Voice and speaker-attribution concurrency:** Per-user track capture, SSRC mapping, silence-gap handling, sliding-window PCM memory release after checkpoint upload, and per-user S3 chunk layout (with legacy flat-chunk fallback) must stay race-free under `CGO_ENABLED=1 go test -race ./...` and stay within the 512Mi gateway pod memory limit. Changes on this path require explicit failure-mode analysis and targeted mutation/boundary verification.

## Discord, worker, and data invariants

3. **Discord response windows and disgo isolation:** Initial responses must complete within 3 seconds (`ictx.reply`). Anything slower must defer first with `ictx.ackLong(ctx, ephemeral, budget)` (~15-minute follow-up window) using a deadline sized to the dependency — never bare `interactionTimeout` (15s) for AI calls, voice handshakes, or object-storage purges. Keep handler bodies disgo-agnostic via `ictx` helpers.
4. **Non-blocking gateway and idempotent Redis jobs:** Offload slow AI work (transcription, summarization, extraction, embedding, art) to `cmd/worker`. Queue delivery is at-least-once (`BRPOPLPUSH`), so every job handler must be idempotent and classify genuinely unretryable errors with `queue.Permanent(err)`.
5. **Append-only idempotent migrations:** Every SQL file in `internal/db/migrations/` re-runs on every boot under a PostgreSQL advisory lock. Use `CREATE TABLE IF NOT EXISTS` / `ADD COLUMN IF NOT EXISTS`, and never edit a shipped migration.
6. **No bare numeric literals:** Operational choices belong in `internal/config/config.go` (default, failure-mode comment, resolver) and must be plumbed in the same commit through `charts/discord-dnd-bot/values.yaml`, `charts/discord-dnd-bot/templates/configmap.yaml`, and `README.md`. Protocol-fixed bounds are named constants with derivation comments.
7. **Completeness budgets, prompts, and DM canon:** Size output token budgets for Discord rendering limits, mark possible truncation with `markTruncated`, and chunk via `discordfmt`. Keep all prompts in `internal/prompts/`. AI extraction only proposes changes for `/review-session`; the DM decides canon.
8. **Structured logs and zero secrets:** Use `logging.FromContext(ctx, log)` so `correlation_id` propagates across gateway and worker; never `fmt.Println`. Never print, log, or commit `DISCORD_TOKEN`, `LITELLM_API_KEY`, or S3/database credentials. Preserve the gateway `Recreate` deployment strategy in the Helm chart.

## Verification, CI, and PR standards

9. **Go 1.26 CGO toolchain and verification gates:** CGO is required for `libopus` decoding (`libopus-dev`, `pkg-config`). Before opening or updating a PR, run and report exact results for:
   - `gofmt -l .`
   - `CGO_ENABLED=1 go build ./...`
   - `CGO_ENABLED=1 go vet ./...`
   - `CGO_ENABLED=1 golangci-lint run ./...`
   - `CGO_ENABLED=1 go test -race ./...`
   - `helm lint charts/discord-dnd-bot` (whenever `charts/` changes)
   - `agy-brief validate` (whenever `workflow/` or anchored docs change)
10. **Pure unit tests and deterministic CI:** Unit tests must run without live PostgreSQL, Redis, S3, or Discord; state end-to-end live-table gaps explicitly rather than faking them. Never bypass or weaken CI checks, `.golangci.yml`, or test assertions, never commit to `main` or force-push, keep GitHub Actions pinned to full commit SHAs, and never run LLM calls in CI.
11. **PR evidence:** Fill out `.github/pull_request_template.md` with measured outputs and conclude with **How to try it**.
