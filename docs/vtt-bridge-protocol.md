# External VTT Bridge Protocol (`/api/vtt/v1`)

This document specifies the HTTP/JSON wire protocol between an external Virtual Tabletop (e.g., a Foundry VTT module, Roll20 bridge, or custom tabletop adapter) and the `discord-dnd-bot` gateway HTTP server.

## Design Goals

- **RPG-system-agnostic:** Character snapshots carry generic `stats`, `currencies`, `inventory`, `meters`, and `statuses` rather than D&D 5e-specific columns, so any RPG system can integrate without schema changes.
- **Offline-safe:** The VTT does not need to be online when players interact with Discord. The bot serves reads from synced snapshots and queues mutations into a transactional outbox with pending-debit currency reservations.
- **Strictly campaign-scoped:** Every bridge bearer token is bound to a single `campaign_id`. Clients cannot read or mutate another campaign's snapshots or outbox rows.

## Authentication

All `/api/vtt/v1/*` endpoints require an HTTP `Authorization` header:

```http
Authorization: Bearer <64-hex-char-token>
```

- Tokens are 256-bit random values generated via `crypto/rand`.
- Only the SHA-256 hex digest is stored in `vtt_bridge_tokens.token_hash`; raw tokens are never persisted or logged.
- Missing, malformed, unknown, or revoked tokens return `401 Unauthorized`.
- Optional `X-Correlation-ID` request headers are propagated into structured gateway logs.

## Request Limits & Conventions

- `Content-Type: application/json` is required on all `POST` endpoints (`415 Unsupported Media Type` otherwise).
- Request bodies are capped at **1 MiB** (`1048576` bytes; `413 Request Entity Too Large` if exceeded).
- Unknown JSON fields are rejected (`400 Bad Request`).
- Error responses use `{"error": "<message>"}`.

## Browser CORS Support

Browser-based VTT clients (such as a Foundry VTT module running in the GM's browser) send cross-origin `OPTIONS` preflight and `Authorization: Bearer` requests. CORS is **disabled by default** (zero CORS headers emitted).

To enable it, set `VTT_BRIDGE_ALLOWED_ORIGINS` (or `config.vtt.allowedOrigins` in Helm) to a comma-separated list of exact `scheme://host[:port]` origins (for example, `http://127.0.0.1:30000,https://vtt.example.com`):

- Wildcard `*` is ignored and never emitted because endpoints use Bearer authentication.
- Responses include `Vary: Origin`. Matching origins receive `Access-Control-Allow-Origin: <origin>`, `Access-Control-Allow-Methods: GET, POST, OPTIONS`, `Access-Control-Allow-Headers: Authorization, Content-Type, X-Correlation-ID`, and `Access-Control-Max-Age: 600`.
- `OPTIONS` preflight requests from an allowlisted origin return `204 No Content` without requiring `Authorization`; non-allowlisted origins receive `403 Forbidden`.

---

## Endpoints

### 1. Push Character Sheet Snapshots

`POST /api/vtt/v1/snapshots`

Upserts a batch of character sheet snapshots for the token's campaign. Each upsert increments the snapshot's `version` and refreshes `synced_at`. Maximum **100 snapshots** per request.

#### Request

```json
{
  "snapshots": [
    {
      "external_actor_id": "Actor.abc123",
      "discord_user_id": "123456789012345678",
      "name": "Lyra",
      "stats": { "str": 10, "dex": 16, "con": 12 },
      "currencies": { "gp": 120, "sp": 5 },
      "inventory": [
        { "id": "Item.1", "name": "Shortbow", "quantity": 1, "metadata": { "equipped": true } }
      ],
      "meters": { "hp": 28, "hp_max": 32 },
      "statuses": ["blessed"]
    }
  ]
}
```

Required per snapshot: `external_actor_id`, `name` (and `name` on any `inventory` item). `campaign_id` is derived from the bearer token and must not be sent in the body.

#### Response (`200 OK`)

```json
{
  "synced": 1,
  "snapshots": [
    {
      "id": "550e8400-e29b-41d4-a716-446655440000",
      "campaign_id": "11111111-2222-3333-4444-555555555555",
      "external_actor_id": "Actor.abc123",
      "discord_user_id": "123456789012345678",
      "name": "Lyra",
      "stats": { "str": 10, "dex": 16, "con": 12 },
      "currencies": { "gp": 120, "sp": 5 },
      "inventory": [
        { "id": "Item.1", "name": "Shortbow", "quantity": 1, "metadata": { "equipped": true } }
      ],
      "meters": { "hp": 28, "hp_max": 32 },
      "statuses": ["blessed"],
      "version": 1,
      "synced_at": "2026-12-22T07:30:00Z"
    }
  ]
}
```

---

### 2. Claim Pending Outbox Mutations

`GET /api/vtt/v1/outbox/pending?limit=50`

Atomically claims up to `limit` (default `50`, range `1..200`) `pending` mutations for the token's campaign in FIFO order using `FOR UPDATE SKIP LOCKED`, transitioning their status to `dispatched`. Dispatched mutations that go unacknowledged for more than **5 minutes** (`vttDispatchLease`) are automatically reclaimed on subsequent polls so a dropped or crashed VTT client cannot permanently lock negative currency reservations.

#### Supported Mutation Kinds

| `kind` | Key fields / `payload` |
| --- | --- |
| `adjust_currency` | `currency_key` (string), `currency_delta` (non-zero int64) |
| `grant_item` | `payload.name` (or Compendium UUID in `payload.item_ref`), optional `quantity`, `metadata` (including optional `metadata.compendium_uuid`) |
| `remove_item` | `payload.name` (required), optional `quantity` |
| `adjust_meter` | `payload.meter` (required), `payload.delta` (int64) |
| `apply_status` | `payload.status` (status ID, label, or Compendium UUID), optional `active` (`true`/`false`), `remove` (bool), `duration`, `metadata.compendium_uuid` |

#### Foundry Compendium UUID Resolution (`grant_item` & `apply_status`)

Foundry VTT clients may resolve any Compendium UUID (a non-empty string starting with `"Compendium."`) via `fromUuid(uuid)` without hardcoding RPG-system pack names:

- **`grant_item`:** Accepts a Compendium `Item` UUID in `payload.item_ref` or as an explicit override in `payload.metadata.compendium_uuid` (while keeping `payload.name` human-readable). The client clones the resolved `Item` via `toObject()`, strips `_id`, stamps `compendiumSource` provenance (`_stats.compendiumSource` and `flags["discord-dnd-bridge"].compendiumSource`), applies `quantity` (or increments `system.quantity` when an identical stackable item is already embedded), and embeds it on the actor.
- **`apply_status`:** Accepts a Compendium `ActiveEffect` UUID in `payload.status` or `payload.metadata.compendium_uuid`. On apply (`active: true` / default), the client clones the resolved `ActiveEffect` via `toObject()`, strips `_id`, stamps `compendiumSource`, and embeds it idempotently (skipping creation if an equivalent effect is already on `actor.effects`). On remove (`active: false` or `remove: true`), the client deletes matching embedded `ActiveEffect` documents (by `compendiumSource`, `flags.core.sourceId`, or resolved document name) and treats missing effects as a no-op.
- **Graceful fallback:** If `fromUuid` is unavailable, returns `null`, throws, or resolves to an unexpected document type (e.g. an `Actor` for `grant_item` or an `Item` for `apply_status`), the client logs a warning and falls back to generic item creation (`defaultItemType`) or `toggleStatusEffect` / module status flags so the outbox mutation still succeeds.

#### Response (`200 OK`)

```json
{
  "mutations": [
    {
      "id": "660e8400-e29b-41d4-a716-446655440000",
      "campaign_id": "11111111-2222-3333-4444-555555555555",
      "external_actor_id": "Actor.abc123",
      "discord_user_id": "123456789012345678",
      "kind": "adjust_currency",
      "payload": { "reason": "Purchased healing potion" },
      "currency_key": "gp",
      "currency_delta": -50,
      "idempotency_key": "downtime-shop-9876",
      "correlation_id": "a1b2c3d4e5f60708",
      "status": "dispatched",
      "created_at": "2026-12-22T07:25:00Z",
      "dispatched_at": "2026-12-22T07:30:01Z"
    }
  ]
}
```

When no mutations are pending, returns `{"mutations": []}`.

---

### 3. Acknowledge a Mutation

`POST /api/vtt/v1/outbox/{id}/ack`

Marks a mutation `applied` or `failed`. Strictly scoped to the token's `campaign_id` — unknown IDs or IDs belonging to another campaign return `404 Not Found`. Repeating an ack with the same terminal status is idempotent (`200 OK`, preserving the original `applied_at`); attempting to flip a terminal mutation to the opposite terminal status (`applied` ↔ `failed`) returns `409 Conflict`.

#### Request

```json
{
  "status": "applied"
}
```

Or on failure (optional `error_message`, truncated to 512 chars):

```json
{
  "status": "failed",
  "error_message": "Actor.abc123 not found in active world"
}
```

#### Response (`200 OK`)

Returns `{"mutation": { ... }}` with the updated status and `applied_at` (when `status == "applied"`).

---

## Idempotency & Offline Currency Reservation Semantics

1. **Idempotency:** Every outbox mutation has a unique `(campaign_id, idempotency_key)`. Retrying an enqueue returns the existing persisted row without creating duplicates. VTT clients should also treat `idempotency_key` as a local deduplication key when applying mutations.
2. **Offline Reservations (`AvailableCurrency`):** While the VTT is offline, the bot computes spendable currency as:

   ```text
   available = snapshot_balance + sum(currency_delta WHERE status IN ('pending', 'dispatched') AND currency_delta < 0)
   ```

   - Pending/dispatched **debits** (`currency_delta < 0`) immediately reserve funds so a player cannot double-spend the same gold across multiple Discord commands before the VTT reconnects.
   - Pending/dispatched **credits** (`currency_delta > 0`) are **not** counted as spendable until the VTT applies them and pushes a fresh snapshot via `POST /api/vtt/v1/snapshots`.
   - Concurrent spends for the same actor are serialized in PostgreSQL by locking the actor's `vtt_character_snapshots` row (`SELECT ... FOR UPDATE`).

---

## Example Foundry VTT Module Sync Loop

```javascript
const BRIDGE_URL = "https://bot.example.com/api/vtt/v1";
const BRIDGE_TOKEN = game.settings.get("dnd-bot-bridge", "token");

async function bridgeFetch(path, options = {}) {
  const res = await fetch(`${BRIDGE_URL}${path}`, {
    ...options,
    headers: {
      "Authorization": `Bearer ${BRIDGE_TOKEN}`,
      "Content-Type": "application/json",
      ...(options.headers || {}),
    },
  });
  if (!res.ok) throw new Error(`VTT bridge ${path} failed: ${res.status}`);
  return res.json();
}

async function syncOnce() {
  // 1. Claim and apply pending outbox mutations first.
  const { mutations } = await bridgeFetch("/outbox/pending?limit=50", { method: "GET" });
  for (const m of mutations) {
    try {
      const actor = game.actors.get(m.external_actor_id);
      if (!actor) throw new Error(`Actor ${m.external_actor_id} not found`);
      await applyGenericMutation(actor, m); // System-specific Foundry adapter
      await bridgeFetch(`/outbox/${m.id}/ack`, {
        method: "POST",
        body: JSON.stringify({ status: "applied" }),
      });
    } catch (err) {
      await bridgeFetch(`/outbox/${m.id}/ack`, {
        method: "POST",
        body: JSON.stringify({ status: "failed", error_message: String(err.message || err) }),
      });
    }
  }

  // 2. Push fresh character snapshots back to the bot.
  const snapshots = game.actors
    .filter((a) => a.hasPlayerOwner)
    .map((a) => toGenericSnapshot(a)); // Maps system sheet -> SheetSnapshot
  if (snapshots.length > 0) {
    await bridgeFetch("/snapshots", {
      method: "POST",
      body: JSON.stringify({ snapshots }),
    });
  }
}

// Run periodically while the GM's Foundry session is open.
Hooks.once("ready", () => {
  if (!game.user.isGM) return;
  syncOnce().catch(console.error);
  setInterval(() => syncOnce().catch(console.error), 30_000);
});
```
