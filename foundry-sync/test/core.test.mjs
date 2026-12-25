import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  DEFAULT_DISABLE_CANVAS,
  DEFAULT_HEALTH_CHECK_INTERVAL_MS,
  DEFAULT_HEALTH_PORT,
  DEFAULT_RECONNECT_BACKOFF_MAX_MS,
  DEFAULT_RECONNECT_BACKOFF_MIN_MS,
  MIN_MAX_SYNC_AGE_MS,
  buildHealthResponse,
  buildReadyResponse,
  calculateBackoffMs,
  classifyPageState,
  computeMaxSyncAgeMs,
  formatLogEntry,
  normalizeFoundryUrl,
  parseConfig,
  redactSecrets,
} from "../src/core.mjs";

describe("normalizeFoundryUrl", () => {
  // Protects canonical URL normalization and rejects unsafe/credentialed URLs.
  it("normalizes http and https URLs and strips trailing slashes", () => {
    assert.equal(normalizeFoundryUrl("http://foundry:30000/"), "http://foundry:30000");
    assert.equal(
      normalizeFoundryUrl("  https://vtt.example.com/subpath///  "),
      "https://vtt.example.com/subpath",
    );
  });

  it("rejects empty, malformed, non-HTTP, and credentialed URLs", () => {
    assert.throws(() => normalizeFoundryUrl(""), /FOUNDRY_URL is required/);
    assert.throws(() => normalizeFoundryUrl("not-a-url"), /not a valid URL/);
    assert.throws(() => normalizeFoundryUrl("ftp://foundry:30000"), /http:\/\/ or https:\/\//);
    assert.throws(
      () => normalizeFoundryUrl("http://user:pass@foundry:30000"),
      /embedded credentials/,
    );
  });
});

describe("parseConfig", () => {
  // Protects required env validation, safe defaults, and range checks.
  it("parses required fields with documented defaults", () => {
    const cfg = parseConfig({
      FOUNDRY_URL: "http://foundry:30000/",
      FOUNDRY_USERNAME: "  discord-bridge  ",
    });

    assert.equal(cfg.foundryUrl, "http://foundry:30000");
    assert.equal(cfg.foundryUsername, "discord-bridge");
    assert.equal(cfg.foundryPassword, "");
    assert.equal(cfg.healthPort, DEFAULT_HEALTH_PORT);
    assert.equal(cfg.healthCheckIntervalMs, DEFAULT_HEALTH_CHECK_INTERVAL_MS);
    assert.equal(cfg.reconnectBackoffMinMs, DEFAULT_RECONNECT_BACKOFF_MIN_MS);
    assert.equal(cfg.reconnectBackoffMaxMs, DEFAULT_RECONNECT_BACKOFF_MAX_MS);
    assert.equal(cfg.disableCanvas, DEFAULT_DISABLE_CANVAS);
    assert.equal(cfg.chromiumExecutablePath, undefined);
  });

  it("accepts explicit overrides including optional password and canvas toggle", () => {
    const cfg = parseConfig({
      FOUNDRY_URL: "https://foundry.internal",
      FOUNDRY_USERNAME: "bridge-bot",
      FOUNDRY_PASSWORD: "s3cr3t!value",
      HEALTH_PORT: "9090",
      HEALTH_CHECK_INTERVAL_MS: "5000",
      RECONNECT_BACKOFF_MIN_MS: "1000",
      RECONNECT_BACKOFF_MAX_MS: "30000",
      DISABLE_CANVAS: "false",
      PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH: "/usr/bin/chromium",
    });

    assert.equal(cfg.foundryPassword, "s3cr3t!value");
    assert.equal(cfg.healthPort, 9090);
    assert.equal(cfg.healthCheckIntervalMs, 5000);
    assert.equal(cfg.reconnectBackoffMinMs, 1000);
    assert.equal(cfg.reconnectBackoffMaxMs, 30000);
    assert.equal(cfg.disableCanvas, false);
    assert.equal(cfg.chromiumExecutablePath, "/usr/bin/chromium");
  });

  it("rejects missing username, invalid port, bad booleans, and inverted backoff", () => {
    assert.throws(
      () => parseConfig({ FOUNDRY_URL: "http://foundry:30000" }),
      /FOUNDRY_USERNAME is required/,
    );
    assert.throws(
      () =>
        parseConfig({
          FOUNDRY_URL: "http://foundry:30000",
          FOUNDRY_USERNAME: "bot",
          HEALTH_PORT: "70000",
        }),
      /HEALTH_PORT must be between/,
    );
    assert.throws(
      () =>
        parseConfig({
          FOUNDRY_URL: "http://foundry:30000",
          FOUNDRY_USERNAME: "bot",
          DISABLE_CANVAS: "maybe",
        }),
      /DISABLE_CANVAS must be a boolean/,
    );
    assert.throws(
      () =>
        parseConfig({
          FOUNDRY_URL: "http://foundry:30000",
          FOUNDRY_USERNAME: "bot",
          RECONNECT_BACKOFF_MIN_MS: "20000",
          RECONNECT_BACKOFF_MAX_MS: "5000",
        }),
      /RECONNECT_BACKOFF_MAX_MS/,
    );
  });
});

describe("calculateBackoffMs", () => {
  // Protects exponential backoff doubling and clamping without overflow.
  it("doubles on each attempt and clamps to [minMs, maxMs]", () => {
    assert.equal(calculateBackoffMs(0, 5000, 60000), 5000);
    assert.equal(calculateBackoffMs(1, 5000, 60000), 10000);
    assert.equal(calculateBackoffMs(2, 5000, 60000), 20000);
    assert.equal(calculateBackoffMs(3, 5000, 60000), 40000);
    assert.equal(calculateBackoffMs(4, 5000, 60000), 60000);
    assert.equal(calculateBackoffMs(50, 5000, 60000), 60000);
    assert.equal(calculateBackoffMs(-3, 5000, 60000), 5000);
    assert.equal(calculateBackoffMs(Number.NaN, 5000, 60000), 5000);
  });
});

describe("secret redaction and structured logging", () => {
  // Protects the invariant that FOUNDRY_PASSWORD is never printed or logged.
  it("redacts raw and URL-encoded secrets from strings", () => {
    const secret = "p@ss/w0rd?123";
    const raw = `login failed with ${secret} and encoded ${encodeURIComponent(secret)}`;
    const redacted = redactSecrets(raw, [secret]);

    assert.equal(redacted.includes(secret), false);
    assert.equal(redacted.includes(encodeURIComponent(secret)), false);
    assert.equal(redacted, "login failed with [REDACTED] and encoded [REDACTED]");
  });

  it("scrubs secret values and sensitive field names in JSON log entries", () => {
    const secret = "super-secret-foundry-pw";
    const line = formatLogEntry(
      "warn",
      `failed using ${secret}`,
      {
        err: new Error(`bad auth: ${secret}`),
        foundryPassword: secret,
        apiToken: "tok-123",
        authorization: "Bearer secret-bearer",
        sessionCookie: "sid=abc123",
        user: "discord-bridge",
      },
      [secret],
      new Date("2026-01-01T00:00:00.000Z"),
    );

    assert.equal(line.includes(secret), false);
    assert.equal(line.includes("tok-123"), false);
    assert.equal(line.includes("secret-bearer"), false);
    assert.equal(line.includes("sid=abc123"), false);

    const parsed = JSON.parse(line);
    assert.equal(parsed.ts, "2026-01-01T00:00:00.000Z");
    assert.equal(parsed.level, "warn");
    assert.equal(parsed.msg, "failed using [REDACTED]");
    assert.equal(parsed.err, "bad auth: [REDACTED]");
    assert.equal(parsed.foundryPassword, "[REDACTED]");
    assert.equal(parsed.apiToken, "[REDACTED]");
    assert.equal(parsed.authorization, "[REDACTED]");
    assert.equal(parsed.sessionCookie, "[REDACTED]");
    assert.equal(parsed.user, "discord-bridge");
  });
});

describe("classifyPageState and health payload formatting", () => {
  // Protects /healthz and /readyz status code and JSON contract.
  it("marks session ready only when game.ready is true and user matches", () => {
    const state = classifyPageState({
      url: "http://foundry:30000/game",
      gameState: {
        ready: true,
        user: "discord-bridge",
        world: "spore-war",
        bridgeActive: true,
        noCanvas: true,
      },
      expectedUsername: "discord-bridge",
    });

    assert.equal(state.ready, true);
    assert.equal(state.status, "ready");
    assert.deepEqual(buildReadyResponse(state), {
      statusCode: 200,
      body: {
        ready: true,
        world: "spore-war",
        user: "discord-bridge",
        bridgeActive: true,
      },
    });
  });

  it("returns 503 when logged in as a different user or redirected to /join or /setup", () => {
    const wrongUser = classifyPageState({
      url: "http://foundry:30000/game",
      gameState: { ready: true, user: "Gamemaster", world: "spore-war", bridgeActive: true },
      expectedUsername: "discord-bridge",
    });
    assert.equal(wrongUser.ready, false);
    assert.equal(wrongUser.status, "wrong_user");
    assert.equal(buildReadyResponse(wrongUser).statusCode, 503);

    const onJoin = classifyPageState({
      url: "http://foundry:30000/join",
      gameState: null,
      expectedUsername: "discord-bridge",
    });
    assert.equal(onJoin.ready, false);
    assert.equal(onJoin.status, "login_required");
    assert.equal(buildReadyResponse(onJoin).statusCode, 503);

    const onSetup = classifyPageState({
      url: "http://foundry:30000/setup",
      gameState: null,
      expectedUsername: "discord-bridge",
    });
    assert.equal(onSetup.ready, false);
    assert.equal(onSetup.status, "setup_or_auth");
    assert.equal(buildReadyResponse(onSetup).statusCode, 503);
  });

  it("formats /healthz as 200 ok", () => {
    assert.deepEqual(buildHealthResponse(), {
      statusCode: 200,
      body: { ok: true },
    });
  });

  // Protects /readyz gating on bridgeActive and bridge sync freshness.
  it("returns 503 when bridgeActive is false even if game.ready is true", () => {
    const state = classifyPageState({
      url: "http://foundry:30000/game",
      gameState: {
        ready: true,
        user: "discord-bridge",
        world: "spore-war",
        bridgeActive: false,
      },
      expectedUsername: "discord-bridge",
    });

    const resp = buildReadyResponse(state);
    assert.equal(resp.statusCode, 503);
    assert.equal(resp.body.ready, false);
    assert.equal(resp.body.status, "bridge_inactive");
    assert.equal(resp.body.bridgeActive, false);
  });

  it("gates /readyz on bridgeHealth sync freshness and startup errors", () => {
    const now = 1_700_000_000_000;
    assert.equal(computeMaxSyncAgeMs(30), MIN_MAX_SYNC_AGE_MS);
    assert.equal(computeMaxSyncAgeMs(60), 180_000);

    // Fresh lastSuccessAt + bridgeActive: true -> 200.
    const fresh = classifyPageState({
      url: "http://foundry:30000/game",
      gameState: {
        ready: true,
        user: "discord-bridge",
        world: "spore-war",
        bridgeActive: true,
        bridgeHealth: {
          lastSuccessAt: now - 30_000,
          lastError: null,
          pollIntervalSeconds: 30,
        },
      },
      expectedUsername: "discord-bridge",
    });
    const freshResp = buildReadyResponse(fresh, now);
    assert.equal(freshResp.statusCode, 200);
    assert.equal(freshResp.body.ready, true);
    assert.equal(freshResp.body.syncAgeMs, 30_000);

    // Stale lastSuccessAt (> maxSyncAgeMs) -> 503.
    const stale = classifyPageState({
      url: "http://foundry:30000/game",
      gameState: {
        ready: true,
        user: "discord-bridge",
        world: "spore-war",
        bridgeActive: true,
        bridgeHealth: {
          lastSuccessAt: now - 125_000,
          lastError: "HTTP 502",
          pollIntervalSeconds: 30,
        },
      },
      expectedUsername: "discord-bridge",
    });
    const staleResp = buildReadyResponse(stale, now);
    assert.equal(staleResp.statusCode, 503);
    assert.equal(staleResp.body.ready, false);
    assert.equal(staleResp.body.status, "sync_stale");
    assert.equal(staleResp.body.lastError, "HTTP 502");

    // Error with no prior success -> 503.
    const errored = classifyPageState({
      url: "http://foundry:30000/game",
      gameState: {
        ready: true,
        user: "discord-bridge",
        world: "spore-war",
        bridgeActive: true,
        bridgeHealth: {
          lastSuccessAt: null,
          lastError: "bridgeToken setting is empty",
          pollIntervalSeconds: 30,
        },
      },
      expectedUsername: "discord-bridge",
    });
    const errResp = buildReadyResponse(errored, now);
    assert.equal(errResp.statusCode, 503);
    assert.equal(errResp.body.ready, false);
    assert.equal(errResp.body.status, "bridge_error");

    // Transient error while still within grace window of recent success -> 200.
    const transient = classifyPageState({
      url: "http://foundry:30000/game",
      gameState: {
        ready: true,
        user: "discord-bridge",
        world: "spore-war",
        bridgeActive: true,
        bridgeHealth: {
          lastSuccessAt: now - 45_000,
          lastError: "temporary timeout",
          pollIntervalSeconds: 30,
        },
      },
      expectedUsername: "discord-bridge",
    });
    const transientResp = buildReadyResponse(transient, now);
    assert.equal(transientResp.statusCode, 200);
    assert.equal(transientResp.body.ready, true);

    // Misconfigured bridge early-return errors (syncEnabled disabled / wrong user) -> 503.
    for (const errMsg of ["syncEnabled setting is disabled", "user is not authorized to sync"]) {
      const misconfigured = classifyPageState({
        url: "http://foundry:30000/game",
        gameState: {
          ready: true,
          user: "discord-bridge",
          world: "spore-war",
          bridgeActive: true,
          bridgeHealth: {
            lastSuccessAt: null,
            lastError: errMsg,
            pollIntervalSeconds: 30,
          },
        },
        expectedUsername: "discord-bridge",
      });
      const resp = buildReadyResponse(misconfigured, now);
      assert.equal(resp.statusCode, 503);
      assert.equal(resp.body.status, "bridge_error");
      assert.equal(resp.body.lastError, errMsg);
    }

    // Silent startup stall: no success and no error within startup grace window -> 200;
    // once readySinceMs exceeds maxSyncAgeMs -> 503 (sync_never_succeeded).
    const stalled = classifyPageState({
      url: "http://foundry:30000/game",
      gameState: {
        ready: true,
        user: "discord-bridge",
        world: "spore-war",
        bridgeActive: true,
        bridgeHealth: {
          lastSuccessAt: null,
          lastError: null,
          pollIntervalSeconds: 30,
        },
      },
      expectedUsername: "discord-bridge",
    });
    const withinGrace = buildReadyResponse({ ...stalled, readySinceMs: now - 30_000 }, now);
    assert.equal(withinGrace.statusCode, 200);
    const pastGrace = buildReadyResponse({ ...stalled, readySinceMs: now - 125_000 }, now);
    assert.equal(pastGrace.statusCode, 503);
    assert.equal(pastGrace.body.ready, false);
    assert.equal(pastGrace.body.status, "sync_never_succeeded");
  });
});
