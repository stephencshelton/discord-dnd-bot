import test from "node:test";
import assert from "node:assert/strict";

import { MODULE_ID, applyMutation } from "../scripts/core.js";

function createMockActor(items = [], appliedKeys = []) {
  const state = {
    items: [...items],
    appliedKeys: [...appliedKeys],
    updates: [],
    deletes: [],
    actorUpdates: [],
  };

  const actor = {
    id: "actor-1",
    name: "Valeros",
    type: "character",
    get items() {
      return state.items;
    },
    flags: {
      [MODULE_ID]: {
        get appliedIdempotencyKeys() {
          return state.appliedKeys;
        },
      },
    },
    async updateEmbeddedDocuments(type, docs) {
      assert.equal(type, "Item");
      state.updates.push(docs);
      for (const patch of docs) {
        const target = state.items.find((it) => String(it.id ?? it._id) === patch._id);
        if (!target) continue;
        if ("system.quantity" in patch) {
          target.system.quantity = patch["system.quantity"];
        }
        if ("system.quantity.value" in patch) {
          target.system.quantity.value = patch["system.quantity.value"];
        }
      }
    },
    async deleteEmbeddedDocuments(type, ids) {
      assert.equal(type, "Item");
      state.deletes.push(ids);
      const idSet = new Set(ids);
      state.items = state.items.filter((it) => !idSet.has(String(it.id ?? it._id)));
    },
    async update(patch) {
      state.actorUpdates.push(patch);
      const keyField = `flags.${MODULE_ID}.appliedIdempotencyKeys`;
      if (keyField in patch) {
        state.appliedKeys = patch[keyField];
      }
    },
  };

  return { actor, state };
}

test("use_item invokes PF2e item.consume() without double-decrementing quantity", async () => {
  let consumeCalls = 0;
  const potion = {
    id: "item-pf2e-1",
    name: "Greater Healing Potion",
    type: "consumable",
    system: { quantity: 3 },
    async consume() {
      consumeCalls++;
      this.system.quantity -= 1;
    },
  };
  const { actor, state } = createMockActor([potion]);

  const res = await applyMutation(actor, {
    kind: "use_item",
    idempotency_key: "use-pf2e-1",
    payload: { name: "greater healing potion", quantity: 2 },
  });

  assert.equal(res.skipped, false);
  assert.equal(consumeCalls, 2);
  assert.equal(potion.system.quantity, 1, "quantity must drop from 3 to 1 with no double-decrement");
  assert.equal(state.updates.length, 0, "no fallback updateEmbeddedDocuments when consume() already decremented");
  assert.equal(state.deletes.length, 0, "no fallback deleteEmbeddedDocuments");
  assert.deepEqual(state.appliedKeys, ["use-pf2e-1"]);

  // Replaying the same idempotency key must be a no-op.
  const replay = await applyMutation(actor, {
    kind: "use_item",
    idempotency_key: "use-pf2e-1",
    payload: { name: "greater healing potion", quantity: 2 },
  });
  assert.equal(replay.skipped, true);
  assert.equal(consumeCalls, 2);
});

test("use_item handles PF2e item.consume() that deletes the last unit from actor.items", async () => {
  let consumeCalls = 0;
  const { actor, state } = createMockActor([]);
  const elixir = {
    id: "item-pf2e-last",
    name: "Elixir of Life",
    type: "consumable",
    system: { quantity: 1 },
    async consume() {
      consumeCalls++;
      state.items = state.items.filter((it) => it.id !== "item-pf2e-last");
    },
  };
  state.items.push(elixir);

  await applyMutation(actor, {
    kind: "use_item",
    idempotency_key: "use-pf2e-last",
    payload: { name: "Elixir of Life", quantity: 1 },
  });

  assert.equal(consumeCalls, 1);
  assert.equal(state.items.length, 0);
  assert.equal(state.updates.length, 0);
  assert.equal(state.deletes.length, 0);
  assert.deepEqual(state.appliedKeys, ["use-pf2e-last"]);
});

test("use_item invokes item.use({ createMessage: false }) and applies fallback decrement when use() does not decrement", async () => {
  const useArgs = [];
  const potion = {
    id: "item-5e-1",
    name: "Potion of Healing",
    type: "consumable",
    system: { quantity: 2 },
    async use(opts) {
      useArgs.push(opts);
    },
  };
  const { actor, state } = createMockActor([potion]);

  await applyMutation(actor, {
    kind: "use_item",
    idempotency_key: "use-5e-1",
    payload: { name: "Potion of Healing", quantity: 1 },
  });

  assert.deepEqual(useArgs, [{ createMessage: false }]);
  assert.equal(potion.system.quantity, 1);
  assert.equal(state.updates.length, 1);
  assert.equal(state.deletes.length, 0);
  assert.deepEqual(state.appliedKeys, ["use-5e-1"]);

  // Using the final unit deletes the item via fallback.
  await applyMutation(actor, {
    kind: "use_item",
    idempotency_key: "use-5e-2",
    payload: { name: "Potion of Healing", quantity: 1 },
  });

  assert.equal(useArgs.length, 2);
  assert.equal(state.items.length, 0);
  assert.deepEqual(state.deletes, [["item-5e-1"]]);
  assert.deepEqual(state.appliedKeys, ["use-5e-1", "use-5e-2"]);
});

test("use_item falls back to decrement/delete for plain items without consume/use and matches itemRef across stacks", async () => {
  const stackA = {
    id: "stack-a",
    name: "Torch",
    type: "gear",
    system: { quantity: 1 },
    flags: { [MODULE_ID]: { itemRef: "item.torch" } },
  };
  const stackB = {
    id: "stack-b",
    name: "Torch",
    type: "gear",
    system: { quantity: 3 },
    flags: { [MODULE_ID]: { itemRef: "item.torch" } },
  };
  const { actor, state } = createMockActor([stackA, stackB]);

  await applyMutation(actor, {
    kind: "use_item",
    idempotency_key: "use-plain-1",
    payload: { item_ref: "item.torch", quantity: 2 },
  });

  assert.deepEqual(state.deletes, [["stack-a"]]);
  assert.equal(state.items.length, 1);
  assert.equal(stackB.system.quantity, 2);
  assert.deepEqual(state.appliedKeys, ["use-plain-1"]);
});

test("use_item throws before recording appliedIdempotencyKeys when item is missing or quantity is insufficient", async () => {
  const potion = {
    id: "item-1",
    name: "Healing Potion",
    type: "consumable",
    system: { quantity: 1 },
  };
  const { actor, state } = createMockActor([potion]);

  await assert.rejects(
    () =>
      applyMutation(actor, {
        kind: "use_item",
        idempotency_key: "use-missing",
        payload: { name: "Nonexistent Elixir", quantity: 1 },
      }),
    /insufficient item quantity/
  );
  assert.deepEqual(state.appliedKeys, [], "must not record idempotency key when item is missing");
  assert.equal(state.actorUpdates.length, 0);

  await assert.rejects(
    () =>
      applyMutation(actor, {
        kind: "use_item",
        idempotency_key: "use-too-many",
        payload: { name: "Healing Potion", quantity: 2 },
      }),
    /insufficient item quantity/
  );
  assert.deepEqual(state.appliedKeys, [], "must not record idempotency key when quantity is insufficient");
  assert.equal(state.actorUpdates.length, 0);
  assert.equal(potion.system.quantity, 1);
});

test("use_item falls back to manual decrement when PF2e item.consume() throws in headless session", async () => {
  let consumeCalls = 0;
  const warnings = [];
  const potion = {
    id: "item-pf2e-throw",
    name: "Minor Healing Potion",
    type: "consumable",
    system: { quantity: 3 },
    async consume() {
      consumeCalls++;
      throw new Error("headless canvas/dialog unavailable");
    },
  };
  const { actor, state } = createMockActor([potion]);

  const res = await applyMutation(
    actor,
    {
      kind: "use_item",
      idempotency_key: "use-consume-throws",
      payload: { name: "Minor Healing Potion", quantity: 2 },
    },
    { warn: (msg, err) => warnings.push({ msg, err }) }
  );

  assert.equal(res.skipped, false);
  assert.equal(consumeCalls, 1, "should stop retrying consume() after first failure and fall back");
  assert.equal(potion.system.quantity, 1, "fallback must decrement remaining quantity from 3 to 1");
  assert.equal(state.updates.length, 1);
  assert.equal(state.deletes.length, 0);
  assert.deepEqual(state.appliedKeys, ["use-consume-throws"]);
  assert.equal(warnings.length, 1);
  assert.match(warnings[0].msg, /item\.consume\(\) failed/);
});

test("use_item falls back to item delete when item.use() throws on final unit", async () => {
  const warnings = [];
  const scroll = {
    id: "item-5e-throw",
    name: "Scroll of Shield",
    type: "consumable",
    system: { quantity: 1 },
    async use() {
      throw new Error("dialog render failed");
    },
  };
  const { actor, state } = createMockActor([scroll]);

  const res = await applyMutation(
    actor,
    {
      kind: "use_item",
      idempotency_key: "use-method-throws",
      payload: { name: "Scroll of Shield", quantity: 1 },
    },
    { warn: (msg, err) => warnings.push({ msg, err }) }
  );

  assert.equal(res.skipped, false);
  assert.equal(state.items.length, 0, "final unit must be deleted via fallback");
  assert.deepEqual(state.deletes, [["item-5e-throw"]]);
  assert.deepEqual(state.appliedKeys, ["use-method-throws"]);
  assert.equal(warnings.length, 1);
  assert.match(warnings[0].msg, /item\.use\(\) failed/);
});
