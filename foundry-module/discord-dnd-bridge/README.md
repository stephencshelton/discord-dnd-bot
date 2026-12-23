# Discord D&D Bridge (Foundry VTT Module)

A generic, RPG-system-agnostic Foundry VTT module (v12–v14) that connects a Foundry world to the `discord-dnd-bot` `/api/vtt/v1` HTTP bridge.

## What It Does

- **Claims and applies outbox mutations** queued by Discord commands (`adjust_currency`, `grant_item`, `remove_item`, `adjust_meter`, `apply_status`) with per-actor idempotency deduplication (`flags["discord-dnd-bridge"].appliedIdempotencyKeys`, ring buffer of 200 keys).
- **Resolves Foundry Compendium UUIDs (`fromUuid`)** for `grant_item` and `apply_status` in a 100% RPG-system-agnostic way, with automatic fallback when a pack is missing or unavailable.
- **Pushes character sheet snapshots** (`stats`, `currencies`, `inventory`, `meters`, `statuses`) for player-owned or linked actors back to the bot so Discord commands can read character state even when Foundry is offline.
- **Runs GM-only** (`game.user.isGM`) with an in-flight guard so overlapping poll intervals never run concurrently.

## Compendium UUID Resolution

When a mutation supplies a Foundry Compendium UUID (any string starting with `"Compendium."`), the module resolves it via `globalThis.fromUuid(uuid)` rather than hardcoding any RPG system or pack names:

- **`grant_item`:** Checks `payload.item_ref` first, then `payload.metadata.compendium_uuid` (so `payload.name` can stay human-readable).
  - Resolves to a Foundry `Item` document, clones via `toObject()`, strips `_id`, stamps `_stats.compendiumSource` and `flags["discord-dnd-bridge"].compendiumSource`, applies `quantity`, and embeds via `actor.createEmbeddedDocuments("Item", [itemData])`.
  - Repeat grants with a new `idempotency_key` increment `system.quantity` on an existing matching stackable item instead of creating duplicates.
  - **Fallback:** If the pack is missing, `fromUuid` returns `null` or throws, or the resolved document is not an `Item`, the module logs a warning and creates a generic `defaultItemType` item so the mutation still succeeds.
- **`apply_status`:** Checks `payload.status` first, then `payload.metadata.compendium_uuid`.
  - **Apply (`active: true` / default):** Resolves to a Foundry `ActiveEffect` document, clones via `toObject()`, strips `_id`, stamps `compendiumSource`, and embeds via `actor.createEmbeddedDocuments("ActiveEffect", [effectData])` (idempotent if an equivalent effect is already on `actor.effects`).
  - **Remove (`active: false` or `remove: true`):** Removes matching embedded `ActiveEffect` documents on `actor.effects` (matched by `compendiumSource`, `flags.core.sourceId`, or resolved document name) via `actor.deleteEmbeddedDocuments("ActiveEffect", ids)` (no-op if none match).
  - **Fallback:** If `fromUuid` returns `null`, throws, or resolves to a non-`ActiveEffect` document on apply, the module logs a warning and falls back to `actor.toggleStatusEffect` (if the status ID is known) or `flags["discord-dnd-bridge"].statuses`.

## Local Development Setup

1. Start the bot stack with the optional Foundry profile from the repository root:

   ```bash
   docker compose --profile foundry up -d
   ```

   This mounts `foundry-module/discord-dnd-bridge` read-only into `/data/Data/modules/discord-dnd-bridge` and pre-configures `VTT_BRIDGE_ALLOWED_ORIGINS` on the `gateway` container for `http://127.0.0.1:30000` and `http://localhost:30000`.
2. Open Foundry at `http://127.0.0.1:30000`, launch a world, and enable **Discord D&D Bridge** under **Game Settings → Manage Modules**.
3. In Discord, generate a campaign-scoped bridge token (e.g. `/vtt-bridge token`).
4. In Foundry under **Game Settings → Configure Settings → Discord D&D Bridge**, configure:
   - **Bridge URL:** base URL of the gateway HTTP server (default `http://127.0.0.1:8080`, matching `compose.yaml`'s default `GATEWAY_HTTP_PORT`).
   - **Bridge Token:** paste the generated bearer token (stored in GM-only world settings; never logged).
   - **Poll Interval (seconds):** default `30` (minimum `5`).
   - **Default Item Type:** leave blank to auto-detect (`gear`, `loot`, `equipment`, `item`, etc.) from the active system's Item document types.
   - **Discord User Map (JSON):** optional mapping of Foundry actor IDs to Discord user IDs.
   - **Enable Background Sync:** check to start periodic syncing.

## GM Macro API

The module exposes a small API on `game.modules.get("discord-dnd-bridge").api`:

```javascript
// Trigger an immediate sync cycle:
await game.modules.get("discord-dnd-bridge").api.syncNow();

// Link a Foundry actor ID to a Discord user ID:
await game.modules.get("discord-dnd-bridge").api.linkActor("AbCdEf123456", "123456789012345678");
```
