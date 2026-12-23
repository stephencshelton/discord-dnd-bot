import test from "node:test";
import assert from "node:assert/strict";

import {
  MODULE_ID,
  applyMutation,
  isCompendiumUuid,
} from "./core.js";

function createMockActor({
  items = [],
  effects = [],
  flags = {},
  statuses = [],
  withToggleStatusEffect = false,
} = {}) {
  const calls = {
    createEmbedded: [],
    updateEmbedded: [],
    deleteEmbedded: [],
    toggleStatusEffect: [],
    updates: [],
  };

  let nextId = 1;
  const actor = {
    id: "actor-1",
    name: "Lyra",
    system: {},
    items: items.map((it) => structuredClone(it)),
    effects: effects.map((ef) => structuredClone(ef)),
    statuses: [...statuses],
    flags: structuredClone(flags),
    async createEmbeddedDocuments(type, docs) {
      const cloned = structuredClone(docs);
      calls.createEmbedded.push({ type, docs: cloned });
      const created = cloned.map((d) => ({
        ...d,
        id: `emb-${nextId++}`,
      }));
      if (type === "Item") {
        actor.items.push(...created);
      } else if (type === "ActiveEffect") {
        actor.effects.push(...created);
      }
      return created;
    },
    async updateEmbeddedDocuments(type, updates) {
      const cloned = structuredClone(updates);
      calls.updateEmbedded.push({ type, updates: cloned });
      if (type === "Item") {
        for (const u of cloned) {
          const target = actor.items.find(
            (it) => String(it.id ?? it._id) === String(u._id)
          );
          if (target && "system.quantity" in u) {
            target.system = { ...(target.system || {}), quantity: u["system.quantity"] };
          } else if (target && "system.quantity.value" in u) {
            const currentQty =
              target.system?.quantity && typeof target.system.quantity === "object"
                ? target.system.quantity
                : {};
            target.system = {
              ...(target.system || {}),
              quantity: { ...currentQty, value: u["system.quantity.value"] },
            };
          }
        }
      }
      return cloned;
    },
    async deleteEmbeddedDocuments(type, ids) {
      const cloned = [...ids];
      calls.deleteEmbedded.push({ type, ids: cloned });
      if (type === "Item") {
        actor.items = actor.items.filter(
          (it) => !cloned.includes(String(it.id ?? it._id))
        );
      } else if (type === "ActiveEffect") {
        actor.effects = actor.effects.filter(
          (ef) => !cloned.includes(String(ef.id ?? ef._id))
        );
      }
      return cloned;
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

  if (withToggleStatusEffect) {
    actor.toggleStatusEffect = async (status, opts) => {
      calls.toggleStatusEffect.push({ status, opts });
    };
  }

  return { actor, calls };
}

function makeCompendiumItemDoc(data) {
  const source = structuredClone(data);
  return {
    documentName: "Item",
    name: source.name,
    toObject() {
      return structuredClone(source);
    },
  };
}

function makeCompendiumEffectDoc(data) {
  const source = structuredClone(data);
  return {
    documentName: "ActiveEffect",
    name: source.name,
    toObject() {
      return structuredClone(source);
    },
  };
}

// Protects Compendium UUID detection against false positives on plain names,
// empty prefixes, and non-string values.
test("isCompendiumUuid detects valid Compendium UUIDs and rejects non-UUIDs", () => {
  assert.equal(isCompendiumUuid("Compendium.world.gear.Item.abc123"), true);
  assert.equal(isCompendiumUuid("  Compendium.pack.effects.ActiveEffect.e1  "), true);
  assert.equal(isCompendiumUuid("Compendium."), false);
  assert.equal(isCompendiumUuid("Healing Potion"), false);
  assert.equal(isCompendiumUuid(""), false);
  assert.equal(isCompendiumUuid(null), false);
  assert.equal(isCompendiumUuid(42), false);
});

// Protects grant_item Compendium resolution via item_ref: calls toObject(),
// strips _id, stamps compendiumSource provenance, applies quantity, and
// preserves arbitrary system-specific fields without mutating the source doc.
test("grant_item resolves Compendium Item UUID via payload.item_ref", async () => {
  const uuid = "Compendium.custom-pack.items.Item.potion01";
  const rawSource = {
    _id: "orig-compendium-id",
    name: "Healing Draught",
    type: "consumable",
    img: "icons/potion.webp",
    system: {
      quantity: 1,
      weight: 0.5,
      customSystemField: "preserve-me",
    },
  };
  const doc = makeCompendiumItemDoc(rawSource);
  const { actor, calls } = createMockActor();
  const warnings = [];

  const result = await applyMutation(
    actor,
    {
      kind: "grant_item",
      idempotency_key: "grant-comp-1",
      payload: {
        item_ref: uuid,
        quantity: 3,
      },
    },
    {
      defaultItemType: "gear",
      resolveUuid: async (requested) => (requested === uuid ? doc : null),
      warn: (msg) => warnings.push(msg),
    }
  );

  assert.equal(result.skipped, false);
  assert.equal(warnings.length, 0);
  assert.equal(calls.createEmbedded.length, 1);
  assert.equal(calls.createEmbedded[0].type, "Item");

  const created = calls.createEmbedded[0].docs[0];
  assert.equal("_id" in created, false, "_id must be stripped for embedded creation");
  assert.equal(created.name, "Healing Draught");
  assert.equal(created.type, "consumable");
  assert.equal(created.system.quantity, 3);
  assert.equal(created.system.customSystemField, "preserve-me");
  assert.equal(created._stats.compendiumSource, uuid);
  assert.equal(created.flags[MODULE_ID].compendiumSource, uuid);
  assert.equal(rawSource._id, "orig-compendium-id", "source fixture must not be mutated");
  assert.deepEqual(actor.flags[MODULE_ID].appliedIdempotencyKeys, ["grant-comp-1"]);
});

// Protects grant_item Compendium resolution via metadata.compendium_uuid when
// payload.name is a human-readable name, and verifies repeat grants with a new
// idempotency key stack onto the existing embedded item instead of duplicating.
test("grant_item resolves metadata.compendium_uuid and stacks on repeat grant", async () => {
  const uuid = "Compendium.world.loot.Item.torch01";
  const doc = makeCompendiumItemDoc({
    _id: "torch-src-id",
    name: "Pitch Torch",
    type: "equipment",
    system: { quantity: 1 },
  });
  const { actor, calls } = createMockActor();

  await applyMutation(
    actor,
    {
      kind: "grant_item",
      idempotency_key: "grant-torch-1",
      payload: {
        name: "Torch",
        quantity: 2,
        metadata: { compendium_uuid: uuid },
      },
    },
    {
      defaultItemType: "loot",
      resolveUuid: async (requested) => (requested === uuid ? doc : null),
    }
  );

  assert.equal(calls.createEmbedded.length, 1);
  assert.equal(actor.items.length, 1);
  assert.equal(actor.items[0].system.quantity, 2);

  // Second grant with a different idempotency key increments the existing stack.
  await applyMutation(
    actor,
    {
      kind: "grant_item",
      idempotency_key: "grant-torch-2",
      payload: {
        name: "Torch",
        quantity: 4,
        metadata: { compendium_uuid: uuid },
      },
    },
    {
      defaultItemType: "loot",
      resolveUuid: async (requested) => (requested === uuid ? doc : null),
    }
  );

  assert.equal(calls.createEmbedded.length, 1, "should not create a duplicate item");
  assert.equal(calls.updateEmbedded.length, 1);
  assert.equal(calls.updateEmbedded[0].type, "Item");
  assert.equal(calls.updateEmbedded[0].updates[0]["system.quantity"], 6);
  assert.equal(actor.items[0].system.quantity, 6);
});

// Protects stackable grant_item updates for RPG systems that model item
// quantity as an object ({ value: N }) instead of a bare number.
test("grant_item stacks repeat grants onto items with object-shaped system.quantity.value", async () => {
  const uuid = "Compendium.world.gear.Item.ration01";
  const doc = makeCompendiumItemDoc({
    _id: "ration-src-id",
    name: "Iron Rations",
    type: "equipment",
    system: { quantity: { value: 1, max: 10 } },
  });
  const { actor, calls } = createMockActor();

  await applyMutation(
    actor,
    {
      kind: "grant_item",
      idempotency_key: "grant-ration-1",
      payload: {
        item_ref: uuid,
        quantity: 2,
      },
    },
    {
      resolveUuid: async (requested) => (requested === uuid ? doc : null),
    }
  );

  assert.equal(calls.createEmbedded.length, 1);
  assert.deepEqual(actor.items[0].system.quantity, { value: 2, max: 10 });

  await applyMutation(
    actor,
    {
      kind: "grant_item",
      idempotency_key: "grant-ration-2",
      payload: {
        item_ref: uuid,
        quantity: 3,
      },
    },
    {
      resolveUuid: async (requested) => (requested === uuid ? doc : null),
    }
  );

  assert.equal(calls.createEmbedded.length, 1, "should stack instead of duplicating");
  assert.equal(calls.updateEmbedded.length, 1);
  assert.equal(calls.updateEmbedded[0].type, "Item");
  assert.equal(calls.updateEmbedded[0].updates[0]["system.quantity.value"], 5);
  assert.deepEqual(actor.items[0].system.quantity, { value: 5, max: 10 });
});

// Protects grant_item graceful fallback when resolveUuid returns null, throws,
// or resolves to a non-Item document (e.g. ActiveEffect or Actor).
test("grant_item falls back to generic defaultItemType on missing, erroring, or non-Item UUID", async () => {
  const uuid = "Compendium.missing.pack.Item.x1";

  const cases = [
    {
      label: "null return",
      resolveUuid: async () => null,
    },
    {
      label: "thrown error",
      resolveUuid: async () => {
        throw new Error("pack locked");
      },
    },
    {
      label: "non-Item document (ActiveEffect)",
      resolveUuid: async () =>
        makeCompendiumEffectDoc({ _id: "ef1", name: "Burning" }),
    },
    {
      label: "non-Item document (Actor)",
      resolveUuid: async () => ({
        documentName: "Actor",
        name: "Goblin",
        toObject: () => ({ _id: "act1", name: "Goblin" }),
      }),
    },
  ];

  for (const tc of cases) {
    const { actor, calls } = createMockActor();
    const warnings = [];

    const result = await applyMutation(
      actor,
      {
        kind: "grant_item",
        idempotency_key: `fallback-${tc.label}`,
        payload: {
          name: "Fallback Lantern",
          quantity: 2,
          metadata: { compendium_uuid: uuid },
        },
      },
      {
        defaultItemType: "gear",
        resolveUuid: tc.resolveUuid,
        warn: (msg) => warnings.push(msg),
      }
    );

    assert.equal(result.skipped, false, tc.label);
    assert.equal(warnings.length, 1, `expected warning for ${tc.label}`);
    assert.equal(calls.createEmbedded.length, 1, tc.label);
    assert.equal(calls.createEmbedded[0].type, "Item", tc.label);
    assert.deepEqual(
      calls.createEmbedded[0].docs[0],
      {
        type: "gear",
        name: "Fallback Lantern",
        system: { quantity: 2, description: "" },
      },
      tc.label
    );
  }
});

// Protects apply_status Compendium ActiveEffect apply, idempotent re-apply,
// and removal via active: false (including both status and metadata.compendium_uuid).
test("apply_status applies, deduplicates, and removes Compendium ActiveEffect UUIDs", async () => {
  const uuid = "Compendium.world.conditions.ActiveEffect.blessed01";
  const doc = makeCompendiumEffectDoc({
    _id: "src-effect-id",
    name: "Blessed",
    icon: "icons/blessed.webp",
    changes: [{ key: "system.bonuses.attack", mode: 2, value: "+1d4" }],
  });
  const { actor, calls } = createMockActor();
  const warnings = [];

  // 1. Apply via payload.status (default active: true).
  await applyMutation(
    actor,
    {
      kind: "apply_status",
      idempotency_key: "status-apply-1",
      payload: {
        status: uuid,
      },
    },
    {
      resolveUuid: async (requested) => (requested === uuid ? doc : null),
      warn: (msg) => warnings.push(msg),
    }
  );

  assert.equal(warnings.length, 0);
  assert.equal(calls.createEmbedded.length, 1);
  assert.equal(calls.createEmbedded[0].type, "ActiveEffect");
  const embedded = calls.createEmbedded[0].docs[0];
  assert.equal("_id" in embedded, false, "_id must be stripped");
  assert.equal(embedded.name, "Blessed");
  assert.equal(embedded.flags[MODULE_ID].compendiumSource, uuid);
  assert.equal(embedded._stats.compendiumSource, uuid);
  assert.equal(actor.effects.length, 1);

  // 2. Re-apply with a new idempotency key and active: true via metadata.compendium_uuid -> idempotent no-op.
  await applyMutation(
    actor,
    {
      kind: "apply_status",
      idempotency_key: "status-apply-2",
      payload: {
        status: "blessed",
        active: true,
        metadata: { compendium_uuid: uuid },
      },
    },
    {
      resolveUuid: async (requested) => (requested === uuid ? doc : null),
      warn: (msg) => warnings.push(msg),
    }
  );

  assert.equal(calls.createEmbedded.length, 1, "re-applying existing effect must be idempotent");
  assert.equal(actor.effects.length, 1);

  // 3. Remove with active: false -> deletes matching embedded ActiveEffect.
  await applyMutation(
    actor,
    {
      kind: "apply_status",
      idempotency_key: "status-remove-1",
      payload: {
        status: uuid,
        active: false,
      },
    },
    {
      resolveUuid: async (requested) => (requested === uuid ? doc : null),
      warn: (msg) => warnings.push(msg),
    }
  );

  assert.equal(calls.deleteEmbedded.length, 1);
  assert.equal(calls.deleteEmbedded[0].type, "ActiveEffect");
  assert.equal(calls.deleteEmbedded[0].ids.length, 1);
  assert.equal(actor.effects.length, 0);

  // 4. Removing again when none present is a clean no-op.
  await applyMutation(
    actor,
    {
      kind: "apply_status",
      idempotency_key: "status-remove-2",
      payload: {
        status: uuid,
        active: false,
      },
    },
    {
      resolveUuid: async (requested) => (requested === uuid ? doc : null),
      warn: (msg) => warnings.push(msg),
    }
  );

  assert.equal(calls.deleteEmbedded.length, 1, "removing absent effect must be a no-op");
});

// Protects apply_status removal matching by flags.core.sourceId and by resolved
// doc.name when an effect was added outside the bridge without module flags.
test("apply_status remove matches embedded ActiveEffect by flags.core.sourceId or resolved name", async () => {
  const uuid = "Compendium.world.conditions.ActiveEffect.haste01";
  const doc = makeCompendiumEffectDoc({
    _id: "src-haste",
    name: "Hasted",
  });
  const { actor, calls } = createMockActor({
    effects: [
      { id: "ef-core", name: "Custom Label", flags: { core: { sourceId: uuid } } },
      { id: "ef-name", name: "Hasted", flags: {} },
      { id: "ef-other", name: "Shielded", flags: {} },
    ],
  });

  await applyMutation(
    actor,
    {
      kind: "apply_status",
      idempotency_key: "status-remove-mixed",
      payload: {
        status: "hasted",
        active: false,
        metadata: { compendium_uuid: uuid },
      },
    },
    {
      resolveUuid: async (requested) => (requested === uuid ? doc : null),
    }
  );

  assert.equal(calls.deleteEmbedded.length, 1);
  assert.equal(calls.deleteEmbedded[0].type, "ActiveEffect");
  assert.deepEqual(calls.deleteEmbedded[0].ids.sort(), ["ef-core", "ef-name"]);
  assert.deepEqual(
    actor.effects.map((e) => e.id),
    ["ef-other"]
  );
});

// Protects apply_status graceful fallback to toggleStatusEffect (when known) or
// module flags when resolveUuid returns null, throws, or returns a non-ActiveEffect.
test("apply_status falls back to toggleStatusEffect or module flag on missing, erroring, or non-ActiveEffect UUID", async () => {
  const uuid = "Compendium.missing.pack.ActiveEffect.poison01";

  const cases = [
    {
      label: "null return -> toggleStatusEffect",
      resolveUuid: async () => null,
      knownStatusIds: ["poisoned"],
      withToggle: true,
    },
    {
      label: "thrown error -> module flag",
      resolveUuid: async () => {
        throw new Error("compendium unavailable");
      },
      knownStatusIds: [],
      withToggle: false,
    },
    {
      label: "non-ActiveEffect document (Item) -> module flag",
      resolveUuid: async () =>
        makeCompendiumItemDoc({ _id: "item1", name: "Poison Vial", type: "loot" }),
      knownStatusIds: [],
      withToggle: false,
    },
  ];

  for (const tc of cases) {
    const { actor, calls } = createMockActor({
      withToggleStatusEffect: tc.withToggle,
    });
    const warnings = [];

    const result = await applyMutation(
      actor,
      {
        kind: "apply_status",
        idempotency_key: `status-fallback-${tc.label}`,
        payload: {
          status: "poisoned",
          metadata: { compendium_uuid: uuid },
        },
      },
      {
        knownStatusIds: tc.knownStatusIds,
        resolveUuid: tc.resolveUuid,
        warn: (msg) => warnings.push(msg),
      }
    );

    assert.equal(result.skipped, false, tc.label);
    assert.equal(warnings.length, 1, `expected warning for ${tc.label}`);
    assert.equal(calls.createEmbedded.length, 0, tc.label);
    if (tc.withToggle) {
      assert.deepEqual(calls.toggleStatusEffect, [
        { status: "poisoned", opts: { active: true } },
      ]);
    } else {
      assert.deepEqual(actor.flags[MODULE_ID].statuses, ["poisoned"], tc.label);
    }
  }
});

// Protects symmetric removal when a Compendium apply_status fell back to
// toggleStatusEffect because the pack was unavailable.
test("apply_status symmetrically removes a toggleStatusEffect fallback when pack is missing", async () => {
  const uuid = "Compendium.missing.pack.ActiveEffect.blinded01";
  const { actor, calls } = createMockActor({ withToggleStatusEffect: true });
  const warnings = [];

  await applyMutation(
    actor,
    {
      kind: "apply_status",
      idempotency_key: "status-toggle-apply",
      payload: {
        status: "blinded",
        active: true,
        metadata: { compendium_uuid: uuid },
      },
    },
    {
      knownStatusIds: ["blinded"],
      resolveUuid: async () => null,
      warn: (msg) => warnings.push(msg),
    }
  );

  assert.equal(warnings.length, 1);
  assert.deepEqual(calls.toggleStatusEffect, [
    { status: "blinded", opts: { active: true } },
  ]);

  await applyMutation(
    actor,
    {
      kind: "apply_status",
      idempotency_key: "status-toggle-remove",
      payload: {
        status: "blinded",
        active: false,
        metadata: { compendium_uuid: uuid },
      },
    },
    {
      knownStatusIds: ["blinded"],
      resolveUuid: async () => null,
      warn: (msg) => warnings.push(msg),
    }
  );

  assert.equal(calls.deleteEmbedded.length, 0);
  assert.deepEqual(calls.toggleStatusEffect, [
    { status: "blinded", opts: { active: true } },
    { status: "blinded", opts: { active: false } },
  ]);
});

// Protects appliedIdempotencyKeys deduplication on Compendium mutations so
// replayed outbox deliveries skip both resolveUuid and actor writes.
test("appliedIdempotencyKeys suppresses duplicate Compendium grant_item and apply_status mutations", async () => {
  const itemUuid = "Compendium.world.gear.Item.rope01";
  const effectUuid = "Compendium.world.effects.ActiveEffect.inspired01";
  const { actor, calls } = createMockActor({
    flags: {
      [MODULE_ID]: {
        appliedIdempotencyKeys: ["dup-item-key", "dup-status-key"],
      },
    },
  });

  let resolveCalls = 0;
  const resolveUuid = async () => {
    resolveCalls += 1;
    return null;
  };

  const itemRes = await applyMutation(
    actor,
    {
      kind: "grant_item",
      idempotency_key: "dup-item-key",
      payload: { item_ref: itemUuid, quantity: 1 },
    },
    { resolveUuid }
  );
  const statusRes = await applyMutation(
    actor,
    {
      kind: "apply_status",
      idempotency_key: "dup-status-key",
      payload: { status: effectUuid, active: true },
    },
    { resolveUuid }
  );

  assert.deepEqual(itemRes, { skipped: true, reason: "already_applied" });
  assert.deepEqual(statusRes, { skipped: true, reason: "already_applied" });
  assert.equal(resolveCalls, 0, "duplicate keys must not trigger compendium lookups");
  assert.equal(calls.createEmbedded.length, 0);
  assert.equal(calls.updates.length, 0);
});
