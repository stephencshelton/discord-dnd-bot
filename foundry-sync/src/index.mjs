/**
 * Headless Playwright companion for Foundry VTT + discord-dnd-bridge.
 *
 * Keeps a single headless Chromium session logged into Foundry VTT as the
 * configured bridge user so the browser-resident `discord-dnd-bridge` module
 * stays active 24/7 without requiring a human GM browser tab to remain open.
 */

import http from "node:http";
import { chromium } from "playwright-core";
import {
  BRIDGE_MODULE_ID,
  buildHealthResponse,
  buildReadyResponse,
  calculateBackoffMs,
  classifyPageState,
  formatLogEntry,
  parseConfig,
} from "./core.mjs";

// Navigation and Foundry boot timeout. Foundry world load (module scripts +
// socket handshake) can take several seconds on cold start.
const PAGE_NAVIGATION_TIMEOUT_MS = 60_000;
const GAME_READY_TIMEOUT_MS = 60_000;
const LOGIN_OR_READY_POLL_MS = 500;
const LOGIN_OR_READY_TIMEOUT_MS = 45_000;

let config;
try {
  config = parseConfig(process.env);
} catch (err) {
  process.stderr.write(
    `${formatLogEntry("error", "invalid configuration", { err: err.message })}\n`,
  );
  process.exit(1);
}

const secrets = config.foundryPassword ? [config.foundryPassword] : [];

function log(level, msg, fields = {}) {
  const line = `${formatLogEntry(level, msg, fields, secrets)}\n`;
  if (level === "error" || level === "warn") {
    process.stderr.write(line);
  } else {
    process.stdout.write(line);
  }
}

let currentState = {
  status: "starting",
  ready: false,
  readySinceMs: null,
  world: null,
  user: null,
  bridgeActive: false,
  bridgeHealth: null,
};

let shuttingDown = false;
let activeBrowser = null;
const shutdownController = new AbortController();

function sleep(ms, signal) {
  return new Promise((resolve) => {
    if (signal?.aborted) {
      resolve();
      return;
    }
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      resolve();
    };
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

function sendJson(res, statusCode, body) {
  const payload = JSON.stringify(body);
  res.writeHead(statusCode, {
    "content-type": "application/json; charset=utf-8",
    "content-length": Buffer.byteLength(payload),
    "cache-control": "no-store",
  });
  res.end(payload);
}

const server = http.createServer((req, res) => {
  const path = (req.url || "/").split("?")[0];
  if (path === "/healthz") {
    const resp = buildHealthResponse();
    sendJson(res, resp.statusCode, resp.body);
    return;
  }
  if (path === "/readyz") {
    const resp = buildReadyResponse(currentState);
    sendJson(res, resp.statusCode, resp.body);
    return;
  }
  sendJson(res, 404, { error: "not found" });
});

async function readGameState(page) {
  return page.evaluate((moduleId) => {
    const g = window.game;
    if (!g) {
      return null;
    }
    let noCanvas = null;
    try {
      if (g.ready && typeof g.settings?.get === "function") {
        noCanvas = Boolean(g.settings.get("core", "noCanvas"));
      }
    } catch {
      noCanvas = null;
    }
    const rawHealth = window.__discordDndBridgeHealth;
    const bridgeHealth =
      rawHealth && typeof rawHealth === "object"
        ? {
            lastSuccessAt:
              typeof rawHealth.lastSuccessAt === "number" ? rawHealth.lastSuccessAt : null,
            lastError: typeof rawHealth.lastError === "string" ? rawHealth.lastError : null,
            pollIntervalSeconds:
              typeof rawHealth.pollIntervalSeconds === "number"
                ? rawHealth.pollIntervalSeconds
                : null,
          }
        : null;
    return {
      ready: g.ready === true,
      user: g.user?.name ?? null,
      world: g.world?.id ?? null,
      bridgeActive: Boolean(g.modules?.get?.(moduleId)?.active),
      bridgeHealth,
      noCanvas,
    };
  }, BRIDGE_MODULE_ID);
}

async function waitForLoginFormOrReady(page, timeoutMs) {
  const deadline = Date.now() + timeoutMs;
  while (!shuttingDown && Date.now() < deadline) {
    const url = page.url();
    const gameState = await readGameState(page).catch(() => null);
    if (gameState?.ready === true) {
      return { kind: "ready", url, gameState };
    }
    const hasLoginSelect = await page
      .locator('select[name="userid"]')
      .first()
      .isVisible()
      .catch(() => false);
    if (hasLoginSelect) {
      return { kind: "login", url, gameState };
    }
    const classified = classifyPageState({
      url,
      gameState,
      expectedUsername: config.foundryUsername,
    });
    if (classified.status === "setup_or_auth") {
      return { kind: "setup", url, gameState };
    }
    await sleep(LOGIN_OR_READY_POLL_MS, shutdownController.signal);
  }
  throw new Error(`timed out after ${timeoutMs}ms waiting for Foundry /join form or game.ready`);
}

async function performLogin(page) {
  const select = page.locator('select[name="userid"]').first();
  await select.waitFor({ state: "visible", timeout: 15_000 });

  const match = await page.evaluate((targetName) => {
    const el = document.querySelector('select[name="userid"]');
    if (!el) {
      return { found: false, available: [] };
    }
    const options = Array.from(el.options);
    const available = options
      .map((opt) => (opt.textContent || "").trim())
      .filter((name) => name.length > 0);
    const hit = options.find((opt) => (opt.textContent || "").trim() === targetName);
    if (!hit) {
      return { found: false, available };
    }
    return { found: true, value: hit.value, available };
  }, config.foundryUsername);

  if (!match.found) {
    throw new Error(
      `Foundry user "${config.foundryUsername}" not found in select[name="userid"] (available: ${match.available.join(", ") || "none"})`,
    );
  }

  await select.selectOption(match.value);

  if (config.foundryPassword.length > 0) {
    const passwordInput = page.locator('input[name="password"]').first();
    if (await passwordInput.isVisible().catch(() => false)) {
      await passwordInput.fill(config.foundryPassword);
    }
  }

  const submitButton = page
    .locator('button[name="join"], button[type="submit"]')
    .first();
  await submitButton.click();

  await page.waitForFunction(() => window.game?.ready === true, null, {
    timeout: GAME_READY_TIMEOUT_MS,
  });
}

async function ensureCanvasDisabled(page) {
  if (!config.disableCanvas) {
    return;
  }
  const alreadyDisabled = await page.evaluate(() => {
    try {
      return window.game?.settings?.get?.("core", "noCanvas") === true;
    } catch {
      return false;
    }
  });
  if (alreadyDisabled) {
    return;
  }

  log("info", "disabling Foundry canvas (core.noCanvas=true) to reduce headless CPU/RAM");
  await page.evaluate(async () => {
    await window.game.settings.set("core", "noCanvas", true);
  });
  await page.reload({
    waitUntil: "domcontentloaded",
    timeout: PAGE_NAVIGATION_TIMEOUT_MS,
  });
  await page.waitForFunction(() => window.game?.ready === true, null, {
    timeout: GAME_READY_TIMEOUT_MS,
  });
}

async function runSession({ onReady } = {}) {
  // --no-sandbox and --disable-setuid-sandbox are required in unprivileged
  // Kubernetes pods running with allowPrivilegeEscalation=false and dropped
  // Linux capabilities; --disable-gpu and --disable-dev-shm-usage prevent
  // software-WebGL and /dev/shm crashes in headless containers.
  const browser = await chromium.launch({
    headless: true,
    executablePath: config.chromiumExecutablePath,
    args: [
      "--disable-gpu",
      "--disable-dev-shm-usage",
      "--no-sandbox",
      "--disable-setuid-sandbox",
    ],
  });
  activeBrowser = browser;

  let fatalDisconnect = null;
  browser.on("disconnected", () => {
    fatalDisconnect = new Error("Chromium browser disconnected");
  });

  try {
    const context = await browser.newContext();
    const page = await context.newPage();
    page.on("crash", () => {
      fatalDisconnect = new Error("Foundry page crashed");
    });
    page.on("close", () => {
      if (!shuttingDown) {
        fatalDisconnect = new Error("Foundry page closed unexpectedly");
      }
    });

    log("info", "navigating to Foundry VTT", {
      foundryUrl: config.foundryUrl,
      username: config.foundryUsername,
    });
    await page.goto(config.foundryUrl, {
      waitUntil: "domcontentloaded",
      timeout: PAGE_NAVIGATION_TIMEOUT_MS,
    });

    const initial = await waitForLoginFormOrReady(page, LOGIN_OR_READY_TIMEOUT_MS);
    if (initial.kind === "setup") {
      throw new Error(
        `Foundry is at setup/auth screen (${initial.url}); launch a world before foundry-sync can join`,
      );
    }
    if (initial.kind === "login") {
      log("info", "Foundry login form detected; joining world", {
        username: config.foundryUsername,
      });
      await performLogin(page);
    }

    await ensureCanvasDisabled(page);

    const firstState = classifyPageState({
      url: page.url(),
      gameState: await readGameState(page),
      expectedUsername: config.foundryUsername,
    });
    const readySinceMs = firstState.ready ? Date.now() : null;
    currentState = { ...firstState, readySinceMs };

    if (!firstState.ready) {
      throw new Error(
        `Foundry session not ready after login (status=${firstState.status}, user=${firstState.user ?? "none"})`,
      );
    }

    // Reset reconnect backoff as soon as the session reaches ready so a later
    // disconnect after hours of uptime reconnects promptly at min backoff.
    if (typeof onReady === "function") {
      onReady();
    }

    log("info", "Foundry session ready", {
      world: firstState.world,
      user: firstState.user,
      bridgeActive: firstState.bridgeActive,
      noCanvas: firstState.noCanvas,
    });

    // Steady-state health polling loop.
    while (!shuttingDown) {
      await sleep(config.healthCheckIntervalMs, shutdownController.signal);
      if (shuttingDown) {
        break;
      }
      if (fatalDisconnect) {
        throw fatalDisconnect;
      }

      const gameState = await readGameState(page);
      const nextState = classifyPageState({
        url: page.url(),
        gameState,
        expectedUsername: config.foundryUsername,
      });
      currentState = { ...nextState, readySinceMs };

      if (!nextState.ready) {
        throw new Error(
          `Foundry session lost readiness (status=${nextState.status}, url=${page.url()})`,
        );
      }
    }
  } finally {
    activeBrowser = null;
    await browser.close().catch(() => {});
  }
}

async function main() {
  await new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(config.healthPort, "0.0.0.0", resolve);
  });

  log("info", "foundry-sync started", {
    foundryUrl: config.foundryUrl,
    username: config.foundryUsername,
    healthPort: config.healthPort,
    healthCheckIntervalMs: config.healthCheckIntervalMs,
    disableCanvas: config.disableCanvas,
  });

  let attempt = 0;
  while (!shuttingDown) {
    try {
      await runSession({
        onReady: () => {
          attempt = 0;
        },
      });
      attempt = 0;
    } catch (err) {
      if (shuttingDown) {
        break;
      }
      currentState = {
        status: "reconnecting",
        ready: false,
        readySinceMs: null,
        world: null,
        user: null,
        bridgeActive: false,
        bridgeHealth: null,
      };
      const delayMs = calculateBackoffMs(
        attempt,
        config.reconnectBackoffMinMs,
        config.reconnectBackoffMaxMs,
      );
      attempt += 1;
      log("warn", "Foundry session interrupted; scheduling reconnect", {
        err,
        attempt,
        backoffMs: delayMs,
      });
      await sleep(delayMs, shutdownController.signal);
    }
  }
}

async function shutdown(signal) {
  if (shuttingDown) {
    return;
  }
  shuttingDown = true;
  currentState = {
    status: "shutting_down",
    ready: false,
    readySinceMs: null,
    world: null,
    user: null,
    bridgeActive: false,
    bridgeHealth: null,
  };
  log("info", "received shutdown signal; closing browser and HTTP server", { signal });
  shutdownController.abort();

  if (activeBrowser) {
    await activeBrowser.close().catch(() => {});
  }
  await new Promise((resolve) => server.close(() => resolve()));
  process.exit(0);
}

process.on("SIGTERM", () => void shutdown("SIGTERM"));
process.on("SIGINT", () => void shutdown("SIGINT"));

main().catch((err) => {
  log("error", "fatal foundry-sync error", { err });
  process.exit(1);
});
