import test from "node:test";
import assert from "node:assert/strict";

import {
  MODULE_ID,
  applyMutation,
  buildSnapshot,
  planMutation,
} from "../scripts/core.js";

class MockCoinsPF2e {
  constructor({ pp = 0, gp = 0, sp = 0, cp = 0 } = {}) {
    this._pp = pp;
    this._gp = gp;
    this._sp = sp;
    this._cp = cp;
  }
  get pp() {
    return this._pp;
  }
  get gp() {
    return this._gp;
  }
  get sp() {
    return this._sp;
  }
  get cp() {
    return this._cp;
  }
  // PF2e's Coins class exposes computed helper getters like copperValue;
  // buildSnapshot must not leak these as currency denominations.
  get copperValue() {
    return this._pp * 1000 + this._gp * 100 + this._sp * 10 + this._cp;
  }
}

function createPF2eMockActor({
  coins = { pp: 1, gp: 50, sp: 12, cp: 0 },
  useCoinsClass = false,
  removeCoinsResult = true,
  withIncreaseCondition = true,
  conditionsActive = [],
  items = [],
  statuses = [],
  effects = [],
  system = {},
  flags = {},
} = {}) {
  const calls = {
    addCoins: [],
    removeCoins: [],
    toggleCondition: [],
    increaseCondition: [],
    updates: [],
    createEmbedded: [],
    updateEmbedded: [],
    deleteEmbedded: [],
  };

  const actor = {
    id: "pf2e-actor-1",
    name: "Ezren",
    type: "character",
    system: structuredClone(system),
    items: items.map((it) => structuredClone(it)),
    effects: effects.map((ef) => structuredClone(ef)),
    statuses: new Set(statuses),
    conditions: {
      active: conditionsActive.map((c) => structuredClone(c)),
    },
    flags: structuredClone(flags),
    inventory: {
      coins: useCoinsClass ? new MockCoinsPF2e(coins) : structuredClone(coins),
      async addCoins(delta) {
        calls.addCoins.push(structuredClone(delta));
        return true;
      },
      async removeCoins(delta) {
        calls.removeCoins.push(structuredClone(delta));
        return removeCoinsResult;
      },
    },
    async toggleCondition(slug, opts) {
      calls.toggleCondition.push({ slug, opts: structuredClone(opts) });
      return true;
    },
    async createEmbeddedDocuments(type, docs) {
      calls.createEmbedded.push({ type, docs: structuredClone(docs) });
      return docs;
    },
    async updateEmbeddedDocuments(type, updates) {
      calls.updateEmbedded.push({ type, updates: structuredClone(updates) });
      return updates;
    },
    async deleteEmbeddedDocuments(type, ids) {
      calls.deleteEmbedded.push({ type, ids: [...ids] });
      return ids;
    },
    async update(diff) {
      const cloned = structuredClone(diff);
      calls.updates.push(cloned);
      for (const [path, val] of Object.entries(cloned)) {
        const parts = path.split(".");
        let cursor = actor;
        for (let i = 0; i < parts.length - 1; i += 1) {
          if (!cursor[parts[i]] || typeof cursor[parts[i]] !== "object") {
            cursor[parts[i]] = {};
          }
          cursor = cursor[parts[i]];
        }
        cursor[parts[parts.length - 1]] = val;
      }
      return actor;
    },
  };

  if (withIncreaseCondition) {
    actor.increaseCondition = async (slug, opts) => {
      calls.increaseCondition.push({ slug, opts: structuredClone(opts) });
      return true;
    };
  }

  return { actor, calls };
}

// Protects PF2e currency extraction from actor.inventory.coins (both plain
// objects and getter-backed Coins class instances) without leaking computed
// properties like copperValue.
test("buildSnapshot reads PF2e actor.inventory.coins and ignores non-denomination helpers", () => {
  const { actor: plainActor } = createPF2eMockActor({
    coins: { pp: 2, gp: 180, sp: 5, cp: 0, copperValue: 20050 },
  });
  const plainSnap = buildSnapshot(plainActor);
  assert.deepEqual(plainSnap.currencies, { pp: 2, gp: 180, sp: 5, cp: 0 });

  const { actor: classActor } = createPF2eMockActor({
    coins: { pp: 1, gp: 40, sp: 3, cp: 7 },
    useCoinsClass: true,
  });
  const classSnap = buildSnapshot(classActor);
  assert.deepEqual(classSnap.currencies, { pp: 1, gp: 40, sp: 3, cp: 7 });
});

// Protects existing DCC/5e system.currency and system.currencies extraction.
test("buildSnapshot preserves DCC/5e system.currency and supports system.currencies", () => {
  const dccSnap = buildSnapshot({
    id: "dcc-1",
    name: "Carl",
    type: "Player",
    system: {
      currency: { gold: 95, silver: 12 },
    },
  });
  assert.deepEqual(dccSnap.currencies, { gold: 95, silver: 12 });

  const pluralSnap = buildSnapshot({
    id: "sys-1",
    name: "Aria",
    type: "character",
    system: {
      currencies: { gp: 45, sp: { value: 8 } },
    },
  });
  assert.deepEqual(pluralSnap.currencies, { gp: 45, sp: 8 });
});

// Protects PF2e adjust_currency via actor.inventory.addCoins / removeCoins,
// including currency alias normalization ("gold" -> "gp", "silver" -> "sp",
// "copper" -> "cp", "platinum" -> "pp").
test("applyMutation routes PF2e adjust_currency through addCoins and removeCoins with alias mapping", async () => {
  const { actor, calls } = createPF2eMockActor();

  await applyMutation(actor, {
    kind: "adjust_currency",
    idempotency_key: "pf2e-add-gold",
    currency_key: "gold",
    currency_delta: 25,
  });
  await applyMutation(actor, {
    kind: "adjust_currency",
    idempotency_key: "pf2e-add-plat",
    currency_key: "platinum",
    currency_delta: 2,
  });
  await applyMutation(actor, {
    kind: "adjust_currency",
    idempotency_key: "pf2e-sub-silver",
    currency_key: "silver",
    currency_delta: -6,
  });
  await applyMutation(actor, {
    kind: "adjust_currency",
    idempotency_key: "pf2e-sub-cp",
    currency_key: "cp",
    currency_delta: -4,
  });

  assert.deepEqual(calls.addCoins, [{ gp: 25 }, { pp: 2 }]);
  assert.deepEqual(calls.removeCoins, [{ sp: 6 }, { cp: 4 }]);
  assert.deepEqual(actor.flags[MODULE_ID].appliedIdempotencyKeys, [
    "pf2e-add-gold",
    "pf2e-add-plat",
    "pf2e-sub-silver",
    "pf2e-sub-cp",
  ]);
});

// Protects PF2e insufficient-funds handling: when removeCoins returns false,
// applyMutation rejects with a clear error and does NOT record the idempotency
// key in actor flags.
test("applyMutation throws on PF2e removeCoins returning false and skips idempotency flag write", async () => {
  const { actor, calls } = createPF2eMockActor({ removeCoinsResult: false });

  await assert.rejects(
    () =>
      applyMutation(actor, {
        kind: "adjust_currency",
        idempotency_key: "pf2e-overdraft",
        currency_key: "gp",
        currency_delta: -500,
      }),
    /insufficient gp balance/i
  );

  assert.deepEqual(calls.removeCoins, [{ gp: 500 }]);
  assert.equal(calls.updates.length, 0, "failed removeCoins must not record idempotency key");
});

// Protects DCC/5e fallback for adjust_currency when actor.inventory does not
// expose addCoins/removeCoins.
test("applyMutation falls back to system.currency actor.update for DCC/5e actors", async () => {
  const updates = [];
  const dccActor = {
    id: "dcc-2",
    name: "Carl",
    system: { currency: { gold: 100 } },
    items: [],
    flags: {},
    async update(diff) {
      updates.push(structuredClone(diff));
      return dccActor;
    },
  };

  await applyMutation(dccActor, {
    kind: "adjust_currency",
    idempotency_key: "dcc-spend-1",
    currency_key: "gold",
    currency_delta: -20,
  });

  assert.equal(updates.length, 1);
  assert.equal(updates[0]["system.currency.gold"], 80);
});

// Protects PF2e condition extraction from actor.conditions.active and embedded
// condition items, deduplicating cleanly with actor.statuses and actor.effects
// while keeping condition items out of carried inventory.
test("buildSnapshot extracts and deduplicates PF2e conditions without leaking them into inventory", () => {
  const { actor } = createPF2eMockActor({
    statuses: ["frightened"],
    conditionsActive: [
      { slug: "frightened", name: "Frightened 2" },
      { slug: "off-guard", name: "Off-Guard" },
      { slug: "inactive-cond", name: "Inactive", active: false },
    ],
    items: [
      { id: "c1", type: "condition", slug: "frightened", name: "Frightened" },
      { id: "c2", type: "condition", slug: "sickened", name: "Sickened 1" },
      { id: "w1", type: "weapon", name: "Staff", system: { quantity: 1 } },
    ],
    effects: [
      { id: "e1", name: "Frightened", statuses: ["frightened"], disabled: false },
      { id: "e2", name: "Heroism", disabled: false },
      { id: "e3", name: "Expired Buff", disabled: true },
    ],
  });

  const snap = buildSnapshot(actor);
  assert.deepEqual(snap.statuses, ["frightened", "off-guard", "sickened", "Heroism"]);
  assert.deepEqual(
    snap.inventory.map((i) => i.name),
    ["Staff"]
  );
});

// Protects PF2e apply_status and remove_status duck-typing via toggleCondition
// and increaseCondition (when value/stacks > 1).
test("applyMutation routes PF2e apply_status and remove_status through toggleCondition and increaseCondition", async () => {
  const { actor, calls } = createPF2eMockActor({ withIncreaseCondition: true });

  await applyMutation(actor, {
    kind: "apply_status",
    idempotency_key: "pf2e-cond-add",
    payload: { status: "Off-Guard" },
  });

  await applyMutation(actor, {
    kind: "apply_status",
    idempotency_key: "pf2e-cond-stack",
    payload: { status: "frightened", stacks: 2 },
  });

  await applyMutation(actor, {
    kind: "remove_status",
    idempotency_key: "pf2e-cond-rem-kind",
    payload: { status: "off-guard" },
  });

  await applyMutation(actor, {
    kind: "apply_status",
    idempotency_key: "pf2e-cond-rem-flag",
    payload: { status: "frightened", active: false },
  });

  assert.deepEqual(calls.toggleCondition, [
    { slug: "off-guard", opts: { active: true } },
    { slug: "off-guard", opts: { active: false } },
    { slug: "frightened", opts: { active: false } },
  ]);
  assert.deepEqual(calls.increaseCondition, [
    { slug: "frightened", opts: { value: 2 } },
  ]);

  // When increaseCondition is absent, stacked apply_status still falls back to toggleCondition.
  const { actor: toggleOnly, calls: toggleOnlyCalls } = createPF2eMockActor({
    withIncreaseCondition: false,
  });
  await applyMutation(toggleOnly, {
    kind: "apply_status",
    idempotency_key: "pf2e-cond-fallback",
    payload: { status: "clumsy", value: 3 },
  });
  assert.deepEqual(toggleOnlyCalls.toggleCondition, [
    { slug: "clumsy", opts: { active: true } },
  ]);
});

// Protects PF2e vitals extraction in buildSnapshot (HP/max/temp, AC, level,
// heroPoints/max, and ability modifiers) alongside zero regressions for DCC.
test("buildSnapshot extracts PF2e vitals (hp, temp_hp, ac, level, heroPoints) and preserves DCC stats", () => {
  const { actor } = createPF2eMockActor({
    system: {
      abilities: {
        str: { mod: 4 },
        dex: { mod: 2 },
        con: { mod: 3 },
      },
      attributes: {
        hp: { value: 180, max: 180, temp: 15 },
        ac: { value: 35 },
      },
      details: {
        level: { value: 15 },
      },
      resources: {
        heroPoints: { value: 2, max: 3 },
      },
    },
  });

  const snap = buildSnapshot(actor);
  assert.deepEqual(snap.stats, { str: 4, dex: 2, con: 3 });
  assert.equal(snap.meters.hp, 180);
  assert.equal(snap.meters.hp_max, 180);
  assert.equal(snap.meters.temp_hp, 15);
  assert.equal(snap.meters.ac, 35);
  assert.equal(snap.meters.level, 15);
  assert.equal(snap.meters.heroPoints, 2);
  assert.equal(snap.meters.heroPoints_max, 3);

  // Zero temp HP should not emit a noisy temp_hp meter.
  const { actor: noTempActor } = createPF2eMockActor({
    system: {
      attributes: {
        hp: { value: 100, max: 120, temp: 0 },
      },
    },
  });
  const noTempSnap = buildSnapshot(noTempActor);
  assert.equal("temp_hp" in noTempSnap.meters, false);

  // DCC actor stats and top-level meters remain intact.
  const dccSnap = buildSnapshot({
    id: "dcc-3",
    name: "Carl",
    type: "Player",
    system: {
      stats: { str: { value: 14 }, agi: { base: 12 } },
      healthPoints: { value: 10, max: 10 },
      level: 3,
      armor: 2,
    },
  });
  assert.deepEqual(dccSnap.stats, { str: 14, agi: 12 });
  assert.equal(dccSnap.meters.healthPoints, 10);
  assert.equal(dccSnap.meters.healthPoints_max, 10);
  assert.equal(dccSnap.meters.level, 3);
  assert.equal(dccSnap.meters.armor, 2);
});

// Protects planMutation purity: custom non-coin currencies on a PF2e actor fall
// back to tagged-item/flag tracking instead of calling addCoins with an unknown key.
test("planMutation falls back to flag/item currency for non-coin keys on PF2e actors", () => {
  const { actor } = createPF2eMockActor();
  const plan = planMutation(actor, {
    kind: "adjust_currency",
    idempotency_key: "pf2e-custom-cur",
    currency_key: "renown",
    currency_delta: 5,
  });

  assert.equal(plan.coinAdjustment, null);
  assert.equal(plan.actorUpdate[`flags.${MODULE_ID}.currencies.renown`], 5);
  assert.equal(plan.itemCreates.length, 1);
});
