/**
 * Pure, dependency-free helpers for the headless Foundry VTT sync companion.
 *
 * Kept separate from src/index.mjs so configuration parsing, backoff math,
 * URL normalization, secret redaction, and health/readiness state transitions
 * are verified by fast unit tests with zero browser or network dependencies.
 */

export const DEFAULT_HEALTH_PORT = 8088;
// 15s polling balances prompt detection of Foundry restarts against minimal
// CDP evaluation overhead on the headless browser.
export const DEFAULT_HEALTH_CHECK_INTERVAL_MS = 15_000;
// 5s initial backoff avoids hammering Foundry while it is still restarting.
export const DEFAULT_RECONNECT_BACKOFF_MIN_MS = 5_000;
// 60s ceiling ensures recovery stays prompt once Foundry comes back online.
export const DEFAULT_RECONNECT_BACKOFF_MAX_MS = 60_000;
export const DEFAULT_DISABLE_CANVAS = true;
export const BRIDGE_MODULE_ID = "discord-dnd-bridge";
// Matches DEFAULT_POLL_INTERVAL_SEC in foundry-module/discord-dnd-bridge/scripts/bridge.js.
export const DEFAULT_BRIDGE_POLL_INTERVAL_SECONDS = 30;
// 2-minute floor prevents /readyz flapping on short poll intervals during
// transient Foundry GC pauses or single network hiccups.
export const MIN_MAX_SYNC_AGE_MS = 120_000;
// Allow 3 missed poll intervals before declaring the bridge sync loop stale.
export const SYNC_STALE_POLL_MULTIPLIER = 3;

const MIN_PORT = 1;
const MAX_PORT = 65_535;
const MIN_HEALTH_INTERVAL_MS = 1_000;
const MIN_BACKOFF_MS = 100;
const SENSITIVE_KEY_PATTERN = /password|secret|token|authorization|cookie/i;

/**
 * Normalize and validate a Foundry VTT base URL.
 * Rejects missing/non-HTTP(S) schemes and embedded credentials so secrets
 * cannot accidentally appear in FOUNDRY_URL or structured logs.
 *
 * @param {string | undefined} rawUrl
 * @returns {string}
 */
export function normalizeFoundryUrl(rawUrl) {
  const trimmed = typeof rawUrl === "string" ? rawUrl.trim() : "";
  if (!trimmed) {
    throw new Error("FOUNDRY_URL is required");
  }

  let parsed;
  try {
    parsed = new URL(trimmed);
  } catch {
    throw new Error(`FOUNDRY_URL is not a valid URL: ${trimmed}`);
  }

  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
    throw new Error(
      `FOUNDRY_URL must use http:// or https:// (got ${parsed.protocol})`,
    );
  }

  if (parsed.username || parsed.password) {
    throw new Error(
      "FOUNDRY_URL must not contain embedded credentials; use FOUNDRY_USERNAME and FOUNDRY_PASSWORD",
    );
  }

  // Strip trailing slashes so path comparisons and navigation URLs are canonical.
  return parsed.toString().replace(/\/+$/, "");
}

/**
 * Parse a boolean environment variable with a fallback default.
 *
 * @param {string} name
 * @param {string | undefined} rawValue
 * @param {boolean} defaultValue
 * @returns {boolean}
 */
export function parseBool(name, rawValue, defaultValue) {
  if (rawValue === undefined || rawValue === null || String(rawValue).trim() === "") {
    return defaultValue;
  }
  const normalized = String(rawValue).trim().toLowerCase();
  if (["true", "1", "yes", "on"].includes(normalized)) {
    return true;
  }
  if (["false", "0", "no", "off"].includes(normalized)) {
    return false;
  }
  throw new Error(`${name} must be a boolean (got "${rawValue}")`);
}

/**
 * Parse a base-10 integer environment variable within inclusive [min, max] bounds.
 *
 * @param {string} name
 * @param {string | undefined} rawValue
 * @param {number} defaultValue
 * @param {{ min: number, max?: number }} bounds
 * @returns {number}
 */
export function parseIntEnv(name, rawValue, defaultValue, { min, max = Number.MAX_SAFE_INTEGER }) {
  if (rawValue === undefined || rawValue === null || String(rawValue).trim() === "") {
    return defaultValue;
  }
  const trimmed = String(rawValue).trim();
  if (!/^-?\d+$/.test(trimmed)) {
    throw new Error(`${name} must be an integer (got "${rawValue}")`);
  }
  const parsed = Number.parseInt(trimmed, 10);
  if (!Number.isSafeInteger(parsed) || parsed < min || parsed > max) {
    throw new Error(`${name} must be between ${min} and ${max} (got ${parsed})`);
  }
  return parsed;
}

/**
 * Parse and validate runtime configuration from environment variables.
 *
 * @param {Record<string, string | undefined>} env
 */
export function parseConfig(env = {}) {
  const foundryUrl = normalizeFoundryUrl(env.FOUNDRY_URL);
  const foundryUsername =
    typeof env.FOUNDRY_USERNAME === "string" ? env.FOUNDRY_USERNAME.trim() : "";
  if (!foundryUsername) {
    throw new Error("FOUNDRY_USERNAME is required");
  }

  const foundryPassword =
    typeof env.FOUNDRY_PASSWORD === "string" ? env.FOUNDRY_PASSWORD : "";

  const healthPort = parseIntEnv("HEALTH_PORT", env.HEALTH_PORT, DEFAULT_HEALTH_PORT, {
    min: MIN_PORT,
    max: MAX_PORT,
  });

  const healthCheckIntervalMs = parseIntEnv(
    "HEALTH_CHECK_INTERVAL_MS",
    env.HEALTH_CHECK_INTERVAL_MS,
    DEFAULT_HEALTH_CHECK_INTERVAL_MS,
    { min: MIN_HEALTH_INTERVAL_MS },
  );

  const reconnectBackoffMinMs = parseIntEnv(
    "RECONNECT_BACKOFF_MIN_MS",
    env.RECONNECT_BACKOFF_MIN_MS,
    DEFAULT_RECONNECT_BACKOFF_MIN_MS,
    { min: MIN_BACKOFF_MS },
  );

  const reconnectBackoffMaxMs = parseIntEnv(
    "RECONNECT_BACKOFF_MAX_MS",
    env.RECONNECT_BACKOFF_MAX_MS,
    DEFAULT_RECONNECT_BACKOFF_MAX_MS,
    { min: MIN_BACKOFF_MS },
  );

  if (reconnectBackoffMaxMs < reconnectBackoffMinMs) {
    throw new Error(
      `RECONNECT_BACKOFF_MAX_MS (${reconnectBackoffMaxMs}) must be >= RECONNECT_BACKOFF_MIN_MS (${reconnectBackoffMinMs})`,
    );
  }

  const disableCanvas = parseBool(
    "DISABLE_CANVAS",
    env.DISABLE_CANVAS,
    DEFAULT_DISABLE_CANVAS,
  );

  const chromiumExecutablePath =
    typeof env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH === "string" &&
    env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH.trim() !== ""
      ? env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH.trim()
      : undefined;

  return Object.freeze({
    foundryUrl,
    foundryUsername,
    foundryPassword,
    healthPort,
    healthCheckIntervalMs,
    reconnectBackoffMinMs,
    reconnectBackoffMaxMs,
    disableCanvas,
    chromiumExecutablePath,
  });
}

/**
 * Compute exponential reconnect backoff clamped to [minMs, maxMs].
 *
 * @param {number} attempt Zero-based consecutive failure count.
 * @param {number} minMs
 * @param {number} maxMs
 * @returns {number}
 */
export function calculateBackoffMs(attempt, minMs, maxMs) {
  const safeMin = Math.max(0, Number.isFinite(minMs) ? minMs : DEFAULT_RECONNECT_BACKOFF_MIN_MS);
  const safeMax = Math.max(safeMin, Number.isFinite(maxMs) ? maxMs : DEFAULT_RECONNECT_BACKOFF_MAX_MS);
  if (!Number.isFinite(attempt) || attempt <= 0) {
    return safeMin;
  }
  // Cap exponent to avoid floating-point Infinity on long outages.
  const exponent = Math.min(Math.floor(attempt), 30);
  const delay = safeMin * 2 ** exponent;
  return Math.min(delay, safeMax);
}

/**
 * Redact any secret values (and their URL-encoded forms) from a string.
 *
 * @param {unknown} input
 * @param {string[]} secrets
 * @returns {string}
 */
export function redactSecrets(input, secrets = []) {
  let output = String(input ?? "");
  for (const secret of secrets) {
    if (typeof secret !== "string" || secret.length === 0) {
      continue;
    }
    output = output.split(secret).join("[REDACTED]");
    const encoded = encodeURIComponent(secret);
    if (encoded !== secret) {
      output = output.split(encoded).join("[REDACTED]");
    }
  }
  return output;
}

/**
 * Format a structured JSON log line while scrubbing secret keys and values.
 *
 * @param {string} level
 * @param {string} msg
 * @param {Record<string, unknown>} fields
 * @param {string[]} secrets
 * @param {Date} now
 * @returns {string}
 */
export function formatLogEntry(level, msg, fields = {}, secrets = [], now = new Date()) {
  const entry = {
    ts: now.toISOString(),
    level,
    msg: redactSecrets(msg, secrets),
  };

  for (const [key, value] of Object.entries(fields)) {
    if (value === undefined) {
      continue;
    }
    if (SENSITIVE_KEY_PATTERN.test(key)) {
      entry[key] = "[REDACTED]";
    } else if (typeof value === "string") {
      entry[key] = redactSecrets(value, secrets);
    } else if (value instanceof Error) {
      entry[key] = redactSecrets(value.message, secrets);
    } else {
      entry[key] = value;
    }
  }

  return JSON.stringify(entry);
}

/**
 * Compute the maximum allowable age of the last successful bridge sync before
 * /readyz reports 503.
 *
 * @param {number | null | undefined} pollIntervalSeconds
 * @returns {number}
 */
export function computeMaxSyncAgeMs(pollIntervalSeconds) {
  const sec =
    typeof pollIntervalSeconds === "number" &&
    Number.isFinite(pollIntervalSeconds) &&
    pollIntervalSeconds > 0
      ? pollIntervalSeconds
      : DEFAULT_BRIDGE_POLL_INTERVAL_SECONDS;
  return Math.max(
    MIN_MAX_SYNC_AGE_MS,
    Math.trunc(sec * SYNC_STALE_POLL_MULTIPLIER * 1000),
  );
}

function normalizeBridgeHealth(rawHealth) {
  if (!rawHealth || typeof rawHealth !== "object") {
    return null;
  }
  return {
    lastSuccessAt:
      typeof rawHealth.lastSuccessAt === "number" && Number.isFinite(rawHealth.lastSuccessAt)
        ? rawHealth.lastSuccessAt
        : null,
    lastError:
      typeof rawHealth.lastError === "string" && rawHealth.lastError.trim() !== ""
        ? rawHealth.lastError.trim()
        : null,
    pollIntervalSeconds:
      typeof rawHealth.pollIntervalSeconds === "number" &&
      Number.isFinite(rawHealth.pollIntervalSeconds) &&
      rawHealth.pollIntervalSeconds > 0
        ? rawHealth.pollIntervalSeconds
        : null,
  };
}

/**
 * Classify the current Foundry browser page into an explicit readiness state.
 *
 * @param {{
 *   url?: string,
 *   gameState?: {
 *     ready?: boolean,
 *     user?: string | null,
 *     world?: string | null,
 *     bridgeActive?: boolean,
 *     bridgeHealth?: {
 *       lastSuccessAt?: number | null,
 *       lastError?: string | null,
 *       pollIntervalSeconds?: number | null,
 *     } | null,
 *     noCanvas?: boolean | null,
 *   } | null,
 *   expectedUsername: string,
 * }} input
 */
export function classifyPageState({ url = "", gameState = null, expectedUsername }) {
  const expected = expectedUsername.trim();
  const actualUser = typeof gameState?.user === "string" ? gameState.user.trim() : null;
  const world = typeof gameState?.world === "string" && gameState.world.trim() !== ""
    ? gameState.world.trim()
    : null;
  const bridgeActive = Boolean(gameState?.bridgeActive);
  const bridgeHealth = normalizeBridgeHealth(gameState?.bridgeHealth);
  const noCanvas = typeof gameState?.noCanvas === "boolean" ? gameState.noCanvas : null;

  if (gameState?.ready === true) {
    if (actualUser === expected) {
      return {
        status: "ready",
        ready: true,
        world,
        user: actualUser,
        bridgeActive,
        bridgeHealth,
        noCanvas,
      };
    }
    return {
      status: "wrong_user",
      ready: false,
      world,
      user: actualUser,
      bridgeActive,
      bridgeHealth,
      noCanvas,
    };
  }

  let pathname = "";
  try {
    pathname = new URL(url).pathname.toLowerCase();
  } catch {
    pathname = String(url).toLowerCase();
  }

  if (pathname.endsWith("/join") || pathname.includes("/join/")) {
    return {
      status: "login_required",
      ready: false,
      world,
      user: actualUser,
      bridgeActive: false,
      bridgeHealth: null,
      noCanvas,
    };
  }

  if (
    pathname.endsWith("/setup") ||
    pathname.includes("/setup/") ||
    pathname.endsWith("/auth") ||
    pathname.includes("/auth/")
  ) {
    return {
      status: "setup_or_auth",
      ready: false,
      world,
      user: actualUser,
      bridgeActive: false,
      bridgeHealth: null,
      noCanvas,
    };
  }

  return {
    status: "loading",
    ready: false,
    world,
    user: actualUser,
    bridgeActive: false,
    bridgeHealth: null,
    noCanvas,
  };
}

/**
 * Build the /healthz HTTP response (always 200 while the process is alive).
 */
export function buildHealthResponse() {
  return {
    statusCode: 200,
    body: { ok: true },
  };
}

/**
 * Build the /readyz HTTP response from the latest classified state.
 * Requires the Foundry session to be ready, the bridge module to be active,
 * and (when bridgeHealth is reported) the latest sync to be fresh without an
 * unrecovered startup error.
 *
 * @param {{
 *   ready: boolean,
 *   status: string,
 *   world?: string | null,
 *   user?: string | null,
 *   bridgeActive?: boolean,
 *   bridgeHealth?: {
 *     lastSuccessAt?: number | null,
 *     lastError?: string | null,
 *     pollIntervalSeconds?: number | null,
 *   } | null,
 * }} state
 * @param {number} [nowMs]
 */
export function buildReadyResponse(state, nowMs = Date.now()) {
  const world = state?.world ?? null;
  const user = state?.user ?? null;
  const bridgeActive = Boolean(state?.bridgeActive);

  if (state?.ready !== true) {
    return {
      statusCode: 503,
      body: {
        ready: false,
        status: state?.status ?? "starting",
        world,
        user,
        bridgeActive,
      },
    };
  }

  if (!bridgeActive) {
    return {
      statusCode: 503,
      body: {
        ready: false,
        status: "bridge_inactive",
        world,
        user,
        bridgeActive: false,
      },
    };
  }

  const health = normalizeBridgeHealth(state?.bridgeHealth);
  if (health) {
    const maxSyncAgeMs = computeMaxSyncAgeMs(health.pollIntervalSeconds);
    const syncAgeMs =
      health.lastSuccessAt !== null ? Math.max(0, nowMs - health.lastSuccessAt) : null;

    if (syncAgeMs !== null && syncAgeMs > maxSyncAgeMs) {
      return {
        statusCode: 503,
        body: {
          ready: false,
          status: "sync_stale",
          world,
          user,
          bridgeActive: true,
          syncAgeMs,
          maxSyncAgeMs,
          lastError: health.lastError,
        },
      };
    }

    if (health.lastError !== null && syncAgeMs === null) {
      return {
        statusCode: 503,
        body: {
          ready: false,
          status: "bridge_error",
          world,
          user,
          bridgeActive: true,
          syncAgeMs: null,
          maxSyncAgeMs,
          lastError: health.lastError,
        },
      };
    }

    // Defense-in-depth: if the session has been ready longer than maxSyncAgeMs
    // without a single successful sync (even when lastError is null), fail
    // /readyz so a silent stall never reports 200 OK indefinitely.
    if (
      syncAgeMs === null &&
      typeof state?.readySinceMs === "number" &&
      Number.isFinite(state.readySinceMs) &&
      Math.max(0, nowMs - state.readySinceMs) > maxSyncAgeMs
    ) {
      return {
        statusCode: 503,
        body: {
          ready: false,
          status: "sync_never_succeeded",
          world,
          user,
          bridgeActive: true,
          syncAgeMs: null,
          maxSyncAgeMs,
          lastError: null,
        },
      };
    }

    return {
      statusCode: 200,
      body: {
        ready: true,
        world,
        user,
        bridgeActive: true,
        syncAgeMs,
        maxSyncAgeMs,
        lastError: health.lastError,
      },
    };
  }

  return {
    statusCode: 200,
    body: {
      ready: true,
      world,
      user,
      bridgeActive: true,
    },
  };
}
