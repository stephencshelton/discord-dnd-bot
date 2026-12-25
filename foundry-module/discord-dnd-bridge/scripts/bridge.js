// Foundry VTT runtime entrypoint for discord-dnd-bridge.
// Runs exclusively for GM clients, claims and applies outbox mutations, and
// pushes generic character snapshots to /api/vtt/v1/*.

import {
  MAX_PORTRAIT_BYTES,
  MODULE_ID,
  applyMutation,
  buildPortraitSyncPayload,
  buildSnapshot,
  isSyncablePortraitUrl,
  resolveDefaultItemType,
  shouldSyncForUser,
} from "./core.js";

const DEFAULT_BRIDGE_URL = "http://127.0.0.1:8080";
const DEFAULT_POLL_INTERVAL_SEC = 30;
const MIN_POLL_INTERVAL_SEC = 5;
const CLAIM_LIMIT = 50;
// Matches vtt.MaxSnapshotsPerBatch on POST /api/vtt/v1/snapshots.
const MAX_SNAPSHOTS_PER_BATCH = 100;

let pollTimerId = null;
let syncInFlight = false;

// In-memory portrait sync caches keyed by Foundry actor.id so each actor's
// avatar is only fetched and uploaded on first sync or when actor.img changes.
const lastPortraitUrlByActor = new Map();
const lastPortraitHashByActor = new Map();

// Health state exposed on globalThis so headless companions (foundry-sync)
// can verify that background sync is actually succeeding rather than merely
// checking that the Foundry module is enabled.
const bridgeHealth = {
  lastSuccessAt: null,
  lastError: null,
  pollIntervalSeconds: DEFAULT_POLL_INTERVAL_SEC,
};
globalThis.__discordDndBridgeHealth = bridgeHealth;

function parseDiscordUserMap(raw) {
  if (typeof raw !== "string" || raw.trim() === "") return {};
  try {
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      return parsed;
    }
  } catch (err) {
    console.warn(`[${MODULE_ID}] Invalid discordUserMap JSON; ignoring.`, err);
  }
  return {};
}

function getKnownStatusIds() {
  const effects = globalThis.CONFIG?.statusEffects;
  if (!Array.isArray(effects)) return [];
  return effects
    .map((e) => (e && typeof e.id === "string" ? e.id : ""))
    .filter((id) => id !== "");
}

function getDefaultItemType() {
  const configured = game.settings.get(MODULE_ID, "defaultItemType");
  const available = game.documentTypes?.Item || [];
  return resolveDefaultItemType(available, configured);
}

function normalizeBaseUrl(rawUrl) {
  return String(rawUrl || DEFAULT_BRIDGE_URL).trim().replace(/\/+$/, "");
}

function isAuthorizedSyncUser() {
  const syncUserName = game.settings.get(MODULE_ID, "syncUserName");
  return shouldSyncForUser(game.user, syncUserName);
}

async function bridgeFetch(path, options = {}) {
  const baseUrl = normalizeBaseUrl(game.settings.get(MODULE_ID, "bridgeUrl"));
  const token = String(game.settings.get(MODULE_ID, "bridgeToken") || "").trim();
  if (!token) {
    throw new Error("bridgeToken setting is empty");
  }

  const headers = {
    Authorization: `Bearer ${token}`,
    ...(options.headers || {}),
  };
  if (options.body !== undefined) {
    headers["Content-Type"] = "application/json";
  }

  const res = await fetch(`${baseUrl}/api/vtt/v1${path}`, {
    ...options,
    headers,
  });
  if (!res.ok) {
    throw new Error(`VTT bridge ${path} failed with HTTP ${res.status}`);
  }
  return res.json();
}

async function ackMutation(id, status, errorMessage = "") {
  const payload = { status };
  if (errorMessage) {
    payload.error_message = errorMessage;
  }
  await bridgeFetch(`/outbox/${encodeURIComponent(id)}/ack`, {
    method: "POST",
    body: JSON.stringify(payload),
  });
}

async function computeSha256Hex(buffer) {
  const subtle = globalThis.crypto?.subtle;
  if (!subtle || typeof subtle.digest !== "function") {
    return "";
  }
  const digest = await subtle.digest("SHA-256", buffer);
  return Array.from(new Uint8Array(digest), (b) => b.toString(16).padStart(2, "0")).join("");
}

/**
 * Best-effort avatar sync for synced player actors. Errors are logged as
 * warnings per actor and never fail the surrounding syncOnce() cycle.
 *
 * @param {Array<object>} actors
 */
async function syncActorPortraits(actors) {
  for (const actor of actors) {
    const imgUrl = actor?.img;
    if (!isSyncablePortraitUrl(imgUrl)) continue;
    if (lastPortraitUrlByActor.get(actor.id) === imgUrl) continue;

    try {
      const res = await fetch(imgUrl);
      if (!res.ok) {
        console.warn(
          `[${MODULE_ID}] Failed to fetch actor portrait for ${actor.name} (${actor.id}): HTTP ${res.status}`
        );
        continue;
      }
      const buf = await res.arrayBuffer();
      if (buf.byteLength === 0 || buf.byteLength > MAX_PORTRAIT_BYTES) {
        console.warn(
          `[${MODULE_ID}] Skipping portrait for ${actor.name} (${actor.id}): invalid size (${buf.byteLength} bytes)`
        );
        lastPortraitUrlByActor.set(actor.id, imgUrl);
        continue;
      }

      const sha256Hex = await computeSha256Hex(buf);
      if (sha256Hex && lastPortraitHashByActor.get(actor.id) === sha256Hex) {
        lastPortraitUrlByActor.set(actor.id, imgUrl);
        continue;
      }

      const payload = buildPortraitSyncPayload(actor, new Uint8Array(buf), sha256Hex);
      await bridgeFetch("/portraits", {
        method: "POST",
        body: JSON.stringify(payload),
      });
      lastPortraitUrlByActor.set(actor.id, imgUrl);
      if (sha256Hex) {
        lastPortraitHashByActor.set(actor.id, sha256Hex);
      }
    } catch (err) {
      console.warn(
        `[${MODULE_ID}] Portrait sync failed for ${actor.name} (${actor.id}):`,
        err
      );
    }
  }
}

/**
 * Runs a single sync cycle: claim pending outbox mutations, apply and ack each,
 * then push updated character snapshots. Guarded against overlapping runs.
 */
export async function syncOnce() {
  if (!game.user?.isGM) {
    bridgeHealth.lastError = "current Foundry user is not a GM";
    return { skipped: true, reason: "not_gm" };
  }
  if (!isAuthorizedSyncUser()) {
    bridgeHealth.lastError = "user is not authorized to sync";
    return { skipped: true, reason: "wrong_sync_user" };
  }
  if (syncInFlight) {
    return { skipped: true, reason: "in_flight" };
  }

  const token = String(game.settings.get(MODULE_ID, "bridgeToken") || "").trim();
  if (!token) {
    bridgeHealth.lastError = "bridgeToken setting is empty";
    return { skipped: true, reason: "no_token" };
  }

  syncInFlight = true;
  try {
    const defaultItemType = getDefaultItemType();
    const knownStatusIds = getKnownStatusIds();
    const discordUserMap = parseDiscordUserMap(
      game.settings.get(MODULE_ID, "discordUserMap")
    );

    const resolveUuid = async (uuid) => {
      // Prefer Foundry v13/v14 namespaced fromUuid to avoid deprecation warnings
      // while remaining compatible with Foundry v12's global fromUuid.
      const fromUuidFn = globalThis.foundry?.utils?.fromUuid ?? globalThis.fromUuid;
      return typeof fromUuidFn === "function" ? fromUuidFn(uuid) : null;
    };

    // 1. Claim and apply pending outbox mutations before pushing snapshots.
    const { mutations = [] } = await bridgeFetch(
      `/outbox/pending?limit=${CLAIM_LIMIT}`,
      { method: "GET" }
    );

    let appliedCount = 0;
    let failedCount = 0;

    for (const m of mutations) {
      let applyErr = null;
      try {
        const actor = game.actors.get(m.external_actor_id);
        if (!actor) {
          throw new Error(`Actor ${m.external_actor_id} not found in active world`);
        }
        await applyMutation(actor, m, {
          defaultItemType,
          knownStatusIds,
          resolveUuid,
        });
      } catch (err) {
        applyErr = err;
      }

      if (applyErr !== null) {
        failedCount += 1;
        const msg = applyErr instanceof Error ? applyErr.message : String(applyErr);
        console.warn(`[${MODULE_ID}] Failed to apply mutation ${m.id}: ${msg}`);
        try {
          await ackMutation(m.id, "failed", msg);
        } catch (ackErr) {
          console.error(`[${MODULE_ID}] Failed to ack failed mutation ${m.id}`, ackErr);
        }
        continue;
      }

      // Apply succeeded. If the applied-ack fails due to a transient network
      // error, log and leave it unacknowledged so the server's dispatch lease
      // reclaims it and retries cleanly (idempotency_key deduplication prevents
      // double-application). Never send "failed" for an already-applied mutation.
      try {
        await ackMutation(m.id, "applied");
        appliedCount += 1;
      } catch (ackErr) {
        console.error(
          `[${MODULE_ID}] Mutation ${m.id} applied locally but failed to ack; will be reclaimed after dispatch lease`,
          ackErr
        );
      }
    }

    // 2. Push fresh snapshots for player-owned actors or explicitly linked actors.
    const snapshots = [];
    const syncedActors = [];
    for (const actor of game.actors) {
      const isLinked =
        Object.prototype.hasOwnProperty.call(discordUserMap, actor.id) ||
        Boolean(actor.flags?.[MODULE_ID]?.discordUserId);
      if (!actor.hasPlayerOwner && !isLinked) continue;
      const snap = buildSnapshot(actor, { discordUserMap });
      if (!snap.external_actor_id || !snap.name) {
        console.warn(
          `[${MODULE_ID}] Skipping actor snapshot missing external_actor_id or name`,
          { id: actor.id, name: actor.name }
        );
        continue;
      }
      snapshots.push(snap);
      syncedActors.push(actor);
    }

    for (let i = 0; i < snapshots.length; i += MAX_SNAPSHOTS_PER_BATCH) {
      const batch = snapshots.slice(i, i + MAX_SNAPSHOTS_PER_BATCH);
      await bridgeFetch("/snapshots", {
        method: "POST",
        body: JSON.stringify({ snapshots: batch }),
      });
    }

    // 3. Best-effort sync of custom raster avatars for synced PCs.
    await syncActorPortraits(syncedActors);

    bridgeHealth.lastSuccessAt = Date.now();
    bridgeHealth.lastError = null;

    return {
      skipped: false,
      applied: appliedCount,
      failed: failedCount,
      syncedSnapshots: snapshots.length,
    };
  } catch (err) {
    bridgeHealth.lastError = String(err?.message || err);
    throw err;
  } finally {
    syncInFlight = false;
  }
}

/**
 * Links a Foundry actor ID to a Discord user ID in the world discordUserMap
 * setting so Discord commands resolve the actor automatically.
 *
 * @param {string} actorId
 * @param {string} discordUserId
 */
export async function linkActor(actorId, discordUserId) {
  if (!game.user?.isGM) {
    throw new Error("Only a GM can link actors to Discord users");
  }
  const cleanActorId = String(actorId ?? "").trim();
  const cleanUserId = String(discordUserId ?? "").trim();
  if (!cleanActorId) {
    throw new Error("actorId is required");
  }
  const map = parseDiscordUserMap(game.settings.get(MODULE_ID, "discordUserMap"));
  if (cleanUserId === "") {
    delete map[cleanActorId];
  } else {
    map[cleanActorId] = cleanUserId;
  }
  await game.settings.set(MODULE_ID, "discordUserMap", JSON.stringify(map, null, 2));
  return map;
}

function restartPolling() {
  if (pollTimerId !== null) {
    clearInterval(pollTimerId);
    pollTimerId = null;
  }
  if (!isAuthorizedSyncUser()) {
    bridgeHealth.lastError = "user is not authorized to sync";
    return;
  }
  if (!game.settings.get(MODULE_ID, "syncEnabled")) {
    bridgeHealth.lastError = "syncEnabled setting is disabled";
    return;
  }

  const rawSec = Number(game.settings.get(MODULE_ID, "pollIntervalSec"));
  const intervalSec =
    Number.isFinite(rawSec) && rawSec >= MIN_POLL_INTERVAL_SEC
      ? Math.trunc(rawSec)
      : DEFAULT_POLL_INTERVAL_SEC;
  bridgeHealth.pollIntervalSeconds = intervalSec;

  syncOnce().catch((err) => console.error(`[${MODULE_ID}] Sync failed:`, err));
  pollTimerId = setInterval(() => {
    syncOnce().catch((err) => console.error(`[${MODULE_ID}] Sync failed:`, err));
  }, intervalSec * 1000);
}

Hooks.once("init", () => {
  game.settings.register(MODULE_ID, "bridgeUrl", {
    name: "Bridge URL",
    hint: "Base URL of the discord-dnd-bot gateway HTTP server (without /api/vtt/v1).",
    scope: "world",
    config: true,
    type: String,
    default: DEFAULT_BRIDGE_URL,
  });

  game.settings.register(MODULE_ID, "bridgeToken", {
    name: "Bridge Token",
    hint: "Campaign-scoped bearer token generated via /vtt-bridge token. Kept private to GM world settings and never logged.",
    scope: "world",
    config: true,
    type: String,
    default: "",
  });

  game.settings.register(MODULE_ID, "pollIntervalSec", {
    name: "Poll Interval (seconds)",
    hint: "How often to claim pending outbox mutations and push updated character snapshots (minimum 5 seconds).",
    scope: "world",
    config: true,
    type: Number,
    default: DEFAULT_POLL_INTERVAL_SEC,
    onChange: () => restartPolling(),
  });

  game.settings.register(MODULE_ID, "syncEnabled", {
    name: "Enable Background Sync",
    hint: "When enabled, the active GM client periodically syncs with the discord-dnd-bot bridge.",
    scope: "world",
    config: true,
    type: Boolean,
    default: false,
    onChange: () => restartPolling(),
  });

  game.settings.register(MODULE_ID, "syncUserName", {
    name: "Sync User Name",
    hint: "Leave blank to allow any connected GM to sync, or set to a dedicated GM username (e.g. discord-bridge) so human GM browsers do not poll a cluster-internal bridgeUrl.",
    scope: "world",
    config: true,
    type: String,
    default: "",
    onChange: () => restartPolling(),
  });

  game.settings.register(MODULE_ID, "defaultItemType", {
    name: "Default Item Type",
    hint: "Embedded Item type used when granting new items. Leave empty to auto-detect from the active game system.",
    scope: "world",
    config: true,
    type: String,
    default: "",
  });

  game.settings.register(MODULE_ID, "discordUserMap", {
    name: "Discord User Map (JSON)",
    hint: "JSON object mapping Foundry actor IDs to Discord user IDs, e.g. {\"ActorId123\": \"123456789012345678\"}.",
    scope: "world",
    config: true,
    type: String,
    default: "{}",
  });
});

Hooks.once("ready", () => {
  const mod = game.modules.get(MODULE_ID);
  if (mod) {
    mod.api = {
      syncNow: () => syncOnce(),
      linkActor: (actorId, discordUserId) => linkActor(actorId, discordUserId),
    };
  }

  if (!isAuthorizedSyncUser()) {
    bridgeHealth.lastError = "user is not authorized to sync";
    return;
  }
  restartPolling();
});
