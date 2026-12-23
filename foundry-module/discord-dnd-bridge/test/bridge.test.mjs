import test from "node:test";
import assert from "node:assert/strict";

import { buildSnapshot, shouldSyncForUser } from "../scripts/core.js";

test("shouldSyncForUser rejects non-GM users regardless of syncUserName", () => {
  assert.equal(shouldSyncForUser(null, ""), false);
  assert.equal(shouldSyncForUser(undefined, ""), false);
  assert.equal(shouldSyncForUser({ name: "Player1", isGM: false }, ""), false);
  assert.equal(
    shouldSyncForUser({ name: "discord-bridge", isGM: false }, "discord-bridge"),
    false
  );
  assert.equal(shouldSyncForUser({ name: "discord-bridge" }, "discord-bridge"), false);
  assert.equal(shouldSyncForUser({ name: "discord-bridge", isGM: "true" }, ""), false);
});

test("shouldSyncForUser allows any GM when syncUserName is blank or whitespace", () => {
  const gm = { name: "Gamemaster", isGM: true };
  assert.equal(shouldSyncForUser(gm, ""), true);
  assert.equal(shouldSyncForUser(gm, "   "), true);
  assert.equal(shouldSyncForUser(gm, undefined), true);
  assert.equal(shouldSyncForUser(gm, null), true);
});

test("shouldSyncForUser matches exact GM username and rejects other GMs when configured", () => {
  const bridgeGM = { name: "discord-bridge", isGM: true };
  const humanGM = { name: "Stephen", isGM: true };
  const wrongCaseGM = { name: "Discord-Bridge", isGM: true };

  assert.equal(shouldSyncForUser(bridgeGM, "discord-bridge"), true);
  assert.equal(shouldSyncForUser(bridgeGM, "  discord-bridge  "), true);
  assert.equal(shouldSyncForUser(humanGM, "discord-bridge"), false);
  assert.equal(shouldSyncForUser(wrongCaseGM, "discord-bridge"), false);
});

test("buildSnapshot emits actor_type for PF2e, DCC, and missing actor types", () => {
  const pf2eChar = buildSnapshot({
    id: "pf2e-1",
    name: "Valeros",
    type: "character",
    system: {},
  });
  assert.equal(pf2eChar.actor_type, "character");

  const pf2eFamiliar = buildSnapshot({
    id: "pf2e-2",
    name: "Pip",
    type: "familiar",
    system: {},
  });
  assert.equal(pf2eFamiliar.actor_type, "familiar");

  const pf2eLoot = buildSnapshot({
    id: "pf2e-3",
    name: "Party Stash",
    type: "loot",
    system: {},
  });
  assert.equal(pf2eLoot.actor_type, "loot");

  const dccPlayer = buildSnapshot({
    id: "dcc-1",
    name: "Grimbold",
    type: "Player",
    system: {},
  });
  assert.equal(dccPlayer.actor_type, "Player");

  const dccNPC = buildSnapshot({
    id: "dcc-2",
    name: "Goblin Guard",
    type: "NPC",
    system: {},
  });
  assert.equal(dccNPC.actor_type, "NPC");

  const untyped = buildSnapshot({
    id: "generic-1",
    name: "Wanderer",
    system: {},
  });
  assert.equal(untyped.actor_type, "");
});
