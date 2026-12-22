// Pure, RPG-system-agnostic core logic for the discord-dnd-bridge Foundry VTT
// module. Intentionally references zero Foundry globals so it can be unit-tested
// directly in Node.

export const MODULE_ID = "discord-dnd-bridge";

// Cap the per-actor idempotency key ring buffer so flag storage stays bounded
// across long campaigns while still deduplicating any replayed outbox delivery.
export const MAX_APPLIED_IDEMPOTENCY_KEYS = 200;

// Ordered fallback list used to auto-detect a suitable embedded Item type when
// the GM has not configured a specific defaultItemType for their RPG system.
export const DEFAULT_ITEM_TYPE_CANDIDATES = [
  "gear",
  "loot",
  "equipment",
  "item",
  "consumable",
  "backpack",
  "object",
];

const RESERVED_METER_KEYS = new Set([
  "stats",
  "abilities",
  "currency",
  "currencies",
  "details",
  "biography",
  "traits",
  "attributes",
  "resources",
  "skills",
  "spells",
  "bonuses",
  "flags",
]);

function isPlainObject(v) {
  return v !== null && typeof v === "object" && !Array.isArray(v);
}

function isFiniteNumber(v) {
  return typeof v === "number" && Number.isFinite(v);
}

function toInt(v) {
  return Math.trunc(v);
}

function toArray(collection) {
  if (!collection) return [];
  if (Array.isArray(collection)) return collection;
  if (typeof collection[Symbol.iterator] === "function") {
    return Array.from(collection);
  }
  return [];
}

function getModuleFlags(doc) {
  const flags = doc?.flags?.[MODULE_ID];
  return isPlainObject(flags) ? flags : {};
}

function extractStatValue(raw) {
  if (isFiniteNumber(raw)) return toInt(raw);
  if (!isPlainObject(raw)) return null;
  if (isFiniteNumber(raw.value)) return toInt(raw.value);
  if (isFiniteNumber(raw.base)) return toInt(raw.base);
  if (isFiniteNumber(raw.mod)) return toInt(raw.mod);
  return null;
}

function extractItemQuantity(item) {
  const qty = item?.system?.quantity;
  if (isFiniteNumber(qty)) return toInt(qty);
  if (isPlainObject(qty) && isFiniteNumber(qty.value)) return toInt(qty.value);
  return 1;
}

function hasNumericItemQuantity(item) {
  return isFiniteNumber(item?.system?.quantity);
}

function getItemCurrencyKey(item) {
  const key = getModuleFlags(item).currencyKey;
  return typeof key === "string" && key.trim() !== "" ? key.trim() : "";
}

function extractMetersFromObject(obj, target) {
  if (!isPlainObject(obj)) return;
  for (const [key, val] of Object.entries(obj)) {
    if (RESERVED_METER_KEYS.has(key)) continue;
    if (isFiniteNumber(val)) {
      target[key] = toInt(val);
    } else if (isPlainObject(val) && isFiniteNumber(val.value)) {
      target[key] = toInt(val.value);
      if (isFiniteNumber(val.max)) {
        target[`${key}_max`] = toInt(val.max);
      }
    }
  }
}

/**
 * Selects a default embedded Item type from a list of system-supported Item
 * document types.
 *
 * @param {string[]} availableTypes
 * @param {string} [configuredType]
 * @returns {string}
 */
export function resolveDefaultItemType(availableTypes = [], configuredType = "") {
  const trimmed = typeof configuredType === "string" ? configuredType.trim() : "";
  if (trimmed !== "") return trimmed;

  const available = toArray(availableTypes).filter(
    (t) => typeof t === "string" && t.trim() !== "" && t !== "base"
  );
  const byLower = new Map(available.map((t) => [t.toLowerCase(), t]));
  for (const candidate of DEFAULT_ITEM_TYPE_CANDIDATES) {
    if (byLower.has(candidate)) {
      return byLower.get(candidate);
    }
  }
  return available[0] || "item";
}

/**
 * Converts a Foundry-like Actor object into a protocol-compliant SheetSnapshot
 * for POST /api/vtt/v1/snapshots.
 *
 * @param {object} actorLike
 * @param {object} [opts]
 * @param {Record<string, string>} [opts.discordUserMap]
 * @returns {object}
 */
export function buildSnapshot(actorLike, opts = {}) {
  const externalActorID = String(actorLike?.id ?? actorLike?._id ?? "").trim();
  const name = String(actorLike?.name ?? "").trim();
  const system = isPlainObject(actorLike?.system) ? actorLike.system : {};
  const moduleFlags = getModuleFlags(actorLike);
  const userMap = isPlainObject(opts.discordUserMap) ? opts.discordUserMap : {};

  const discordUserID = String(
    userMap[externalActorID] ?? moduleFlags.discordUserId ?? ""
  ).trim();

  // 1. Stats (system.stats or system.abilities).
  const stats = {};
  const statsSource = isPlainObject(system.stats)
    ? system.stats
    : isPlainObject(system.abilities)
      ? system.abilities
      : null;
  if (statsSource) {
    for (const [k, raw] of Object.entries(statsSource)) {
      const val = extractStatValue(raw);
      if (val !== null) {
        stats[k] = val;
      }
    }
  }

  // 2. Currencies + Inventory.
  const currencies = {};
  if (isPlainObject(system.currency)) {
    for (const [k, raw] of Object.entries(system.currency)) {
      if (isFiniteNumber(raw)) {
        currencies[k] = toInt(raw);
      } else if (isPlainObject(raw) && isFiniteNumber(raw.value)) {
        currencies[k] = toInt(raw.value);
      }
    }
  }

  const taggedItemCurrencies = {};
  const inventory = [];
  for (const item of toArray(actorLike?.items)) {
    const currencyKey = getItemCurrencyKey(item);
    if (currencyKey !== "") {
      taggedItemCurrencies[currencyKey] =
        (taggedItemCurrencies[currencyKey] || 0) + extractItemQuantity(item);
      continue;
    }
    const itemName = String(item?.name ?? "").trim();
    if (itemName === "") continue;
    const entry = {
      id: String(item?.id ?? item?._id ?? ""),
      name: itemName,
      quantity: extractItemQuantity(item),
      metadata: {
        type: String(item?.type ?? ""),
      },
    };
    inventory.push(entry);
  }

  for (const [k, v] of Object.entries(taggedItemCurrencies)) {
    if (!Object.prototype.hasOwnProperty.call(currencies, k)) {
      currencies[k] = v;
    }
  }

  if (isPlainObject(moduleFlags.currencies)) {
    for (const [k, raw] of Object.entries(moduleFlags.currencies)) {
      if (
        isFiniteNumber(raw) &&
        !Object.prototype.hasOwnProperty.call(currencies, k)
      ) {
        currencies[k] = toInt(raw);
      }
    }
  }

  // 3. Meters (top-level numeric / {value, max} fields + nested attributes/resources + flag meters).
  const meters = {};
  extractMetersFromObject(system, meters);
  extractMetersFromObject(system.attributes, meters);
  extractMetersFromObject(system.resources, meters);
  if (isPlainObject(moduleFlags.meters)) {
    for (const [k, raw] of Object.entries(moduleFlags.meters)) {
      if (isFiniteNumber(raw)) {
        meters[k] = toInt(raw);
      }
    }
  }

  // 4. Statuses (actor.statuses + flag statuses, deduplicated).
  const statusSet = new Set();
  for (const s of toArray(actorLike?.statuses)) {
    const trimmed = String(s ?? "").trim();
    if (trimmed !== "") statusSet.add(trimmed);
  }
  for (const s of toArray(moduleFlags.statuses)) {
    const trimmed = String(s ?? "").trim();
    if (trimmed !== "") statusSet.add(trimmed);
  }

  const snapshot = {
    external_actor_id: externalActorID,
    name,
    stats,
    currencies,
    inventory,
    meters,
    statuses: Array.from(statusSet),
  };
  if (discordUserID !== "") {
    snapshot.discord_user_id = discordUserID;
  }
  return snapshot;
}

function appendIdempotencyKey(existingKeys, key) {
  const list = toArray(existingKeys).filter((k) => typeof k === "string" && k !== "");
  const next = [...list, key];
  if (next.length > MAX_APPLIED_IDEMPOTENCY_KEYS) {
    return next.slice(next.length - MAX_APPLIED_IDEMPOTENCY_KEYS);
  }
  return next;
}

function parsePositiveQuantity(raw, defaultValue = 1) {
  if (raw === undefined || raw === null) return defaultValue;
  if (!isFiniteNumber(raw) || toInt(raw) !== raw || raw <= 0) {
    throw new Error("item quantity must be a positive integer");
  }
  return raw;
}

/**
 * Purely plans a protocol mutation against an actor snapshot without mutating
 * the actor. Throws an Error when the mutation is invalid or cannot be applied
 * (e.g. insufficient currency or insufficient item quantity).
 *
 * @param {object} actorLike
 * @param {object} mutation
 * @param {object} [opts]
 * @param {string} [opts.defaultItemType]
 * @param {Iterable<string>} [opts.knownStatusIds]
 * @returns {object}
 */
export function planMutation(actorLike, mutation, opts = {}) {
  if (!actorLike) {
    throw new Error("actor is required");
  }
  if (!isPlainObject(mutation)) {
    throw new Error("mutation must be an object");
  }

  const idempotencyKey = String(mutation.idempotency_key ?? "").trim();
  if (idempotencyKey === "") {
    throw new Error("mutation.idempotency_key is required");
  }

  const moduleFlags = getModuleFlags(actorLike);
  const appliedKeys = toArray(moduleFlags.appliedIdempotencyKeys);
  if (appliedKeys.includes(idempotencyKey)) {
    return { skipped: true, reason: "already_applied" };
  }

  const system = isPlainObject(actorLike.system) ? actorLike.system : {};
  const items = toArray(actorLike.items);
  const payload = isPlainObject(mutation.payload) ? mutation.payload : {};
  const defaultItemType =
    typeof opts.defaultItemType === "string" && opts.defaultItemType.trim() !== ""
      ? opts.defaultItemType.trim()
      : "item";
  const knownStatusIds = new Set(toArray(opts.knownStatusIds).map(String));

  const actorUpdate = {
    [`flags.${MODULE_ID}.appliedIdempotencyKeys`]: appendIdempotencyKey(
      appliedKeys,
      idempotencyKey
    ),
  };
  const itemCreates = [];
  const itemUpdates = [];
  const itemDeletes = [];
  let statusToggle = null;

  switch (mutation.kind) {
    case "adjust_currency": {
      const currencyKey = String(mutation.currency_key ?? "").trim();
      const delta = mutation.currency_delta;
      if (currencyKey === "") {
        throw new Error("currency_key is required");
      }
      if (!isFiniteNumber(delta) || toInt(delta) !== delta || delta === 0) {
        throw new Error("currency_delta must be a non-zero integer");
      }

      if (isPlainObject(system.currency)) {
        const rawCur = system.currency[currencyKey];
        if (isFiniteNumber(rawCur)) {
          const current = toInt(rawCur);
          const next = current + delta;
          if (next < 0) {
            throw new Error(`insufficient ${currencyKey} balance (have ${current}, delta ${delta})`);
          }
          actorUpdate[`system.currency.${currencyKey}`] = next;
          break;
        }
        if (isPlainObject(rawCur) && isFiniteNumber(rawCur.value)) {
          const current = toInt(rawCur.value);
          const next = current + delta;
          if (next < 0) {
            throw new Error(`insufficient ${currencyKey} balance (have ${current}, delta ${delta})`);
          }
          actorUpdate[`system.currency.${currencyKey}.value`] = next;
          break;
        }
      }

      const lowerKey = currencyKey.toLowerCase();
      const taggedItem =
        items.find((it) => getItemCurrencyKey(it) === currencyKey) ||
        items.find((it) => String(it?.name ?? "").trim().toLowerCase() === lowerKey);

      const flagBalance =
        isPlainObject(moduleFlags.currencies) && isFiniteNumber(moduleFlags.currencies[currencyKey])
          ? toInt(moduleFlags.currencies[currencyKey])
          : 0;
      const current = taggedItem ? extractItemQuantity(taggedItem) : flagBalance;
      const next = current + delta;
      if (next < 0) {
        throw new Error(`insufficient ${currencyKey} balance (have ${current}, delta ${delta})`);
      }

      if (taggedItem) {
        itemUpdates.push({
          _id: String(taggedItem.id ?? taggedItem._id),
          "system.quantity": next,
          [`flags.${MODULE_ID}.currencyKey`]: currencyKey,
        });
      } else if (next > 0) {
        itemCreates.push({
          name: currencyKey,
          type: defaultItemType,
          system: { quantity: next },
          flags: {
            [MODULE_ID]: { currencyKey },
          },
        });
      }
      actorUpdate[`flags.${MODULE_ID}.currencies.${currencyKey}`] = next;
      break;
    }

    case "grant_item": {
      const itemName = String(payload.name ?? "").trim();
      if (itemName === "") {
        throw new Error("payload.name is required for grant_item");
      }
      const quantity = parsePositiveQuantity(payload.quantity, 1);
      const lowerName = itemName.toLowerCase();
      const existing = items.find(
        (it) =>
          getItemCurrencyKey(it) === "" &&
          String(it?.name ?? "").trim().toLowerCase() === lowerName &&
          hasNumericItemQuantity(it)
      );

      if (existing) {
        const nextQty = toInt(existing.system.quantity) + quantity;
        itemUpdates.push({
          _id: String(existing.id ?? existing._id),
          "system.quantity": nextQty,
        });
      } else {
        const description =
          (isPlainObject(payload.metadata) && typeof payload.metadata.description === "string"
            ? payload.metadata.description
            : typeof payload.description === "string"
              ? payload.description
              : "") || "";
        itemCreates.push({
          type: defaultItemType,
          name: itemName,
          system: {
            quantity,
            description,
          },
        });
      }
      break;
    }

    case "remove_item": {
      const itemName = String(payload.name ?? "").trim();
      if (itemName === "") {
        throw new Error("payload.name is required for remove_item");
      }
      const quantity = parsePositiveQuantity(payload.quantity, 1);
      const lowerName = itemName.toLowerCase();
      const existing = items.find(
        (it) =>
          getItemCurrencyKey(it) === "" &&
          String(it?.name ?? "").trim().toLowerCase() === lowerName
      );
      if (!existing) {
        throw new Error(`insufficient item quantity: ${itemName} not found`);
      }
      const currentQty = extractItemQuantity(existing);
      if (currentQty < quantity) {
        throw new Error(
          `insufficient item quantity: have ${currentQty} of ${itemName}, need ${quantity}`
        );
      }
      const remaining = currentQty - quantity;
      if (remaining === 0) {
        itemDeletes.push(String(existing.id ?? existing._id));
      } else {
        itemUpdates.push({
          _id: String(existing.id ?? existing._id),
          "system.quantity": remaining,
        });
      }
      break;
    }

    case "adjust_meter": {
      const meter = String(payload.meter ?? "").trim();
      const delta = payload.delta;
      if (meter === "") {
        throw new Error("payload.meter is required for adjust_meter");
      }
      if (!isFiniteNumber(delta) || toInt(delta) !== delta) {
        throw new Error("payload.delta must be an integer");
      }
      const meterContainers = [
        { prefix: "system", obj: system },
        { prefix: "system.attributes", obj: system.attributes },
        { prefix: "system.resources", obj: system.resources },
      ];
      let matched = false;
      for (const { prefix, obj } of meterContainers) {
        if (!isPlainObject(obj)) continue;
        const raw = obj[meter];
        if (isFiniteNumber(raw)) {
          actorUpdate[`${prefix}.${meter}`] = toInt(raw) + delta;
          matched = true;
          break;
        }
        if (isPlainObject(raw) && isFiniteNumber(raw.value)) {
          actorUpdate[`${prefix}.${meter}.value`] = toInt(raw.value) + delta;
          matched = true;
          break;
        }
      }
      if (!matched) {
        const current =
          isPlainObject(moduleFlags.meters) && isFiniteNumber(moduleFlags.meters[meter])
            ? toInt(moduleFlags.meters[meter])
            : 0;
        actorUpdate[`flags.${MODULE_ID}.meters.${meter}`] = current + delta;
      }
      break;
    }

    case "apply_status": {
      const status = String(payload.status ?? "").trim();
      if (status === "") {
        throw new Error("payload.status is required for apply_status");
      }
      const remove = Boolean(payload.remove);
      if (typeof actorLike.toggleStatusEffect === "function" && knownStatusIds.has(status)) {
        statusToggle = { status, active: !remove };
      } else {
        const current = toArray(moduleFlags.statuses)
          .map((s) => String(s ?? "").trim())
          .filter((s) => s !== "");
        const set = new Set(current);
        if (remove) {
          set.delete(status);
        } else {
          set.add(status);
        }
        actorUpdate[`flags.${MODULE_ID}.statuses`] = Array.from(set);
      }
      break;
    }

    default:
      throw new Error(`unsupported mutation kind: ${String(mutation.kind)}`);
  }

  return {
    skipped: false,
    actorUpdate,
    itemCreates,
    itemUpdates,
    itemDeletes,
    statusToggle,
  };
}

/**
 * Applies a protocol mutation to a Foundry Actor (or compatible mock).
 * Embedded item / status operations run before recording the idempotency key
 * in actor flags so a failed operation is never marked as applied.
 *
 * @param {object} actor
 * @param {object} mutation
 * @param {object} [opts]
 * @returns {Promise<{ skipped: boolean, reason?: string, plan?: object }>}
 */
export async function applyMutation(actor, mutation, opts = {}) {
  const plan = planMutation(actor, mutation, opts);
  if (plan.skipped) {
    return { skipped: true, reason: plan.reason };
  }

  if (plan.itemCreates.length > 0) {
    await actor.createEmbeddedDocuments("Item", plan.itemCreates);
  }
  if (plan.itemUpdates.length > 0) {
    await actor.updateEmbeddedDocuments("Item", plan.itemUpdates);
  }
  if (plan.itemDeletes.length > 0) {
    await actor.deleteEmbeddedDocuments("Item", plan.itemDeletes);
  }
  if (plan.statusToggle) {
    await actor.toggleStatusEffect(plan.statusToggle.status, {
      active: plan.statusToggle.active,
    });
  }
  if (Object.keys(plan.actorUpdate).length > 0) {
    await actor.update(plan.actorUpdate);
  }

  return { skipped: false, plan };
}
