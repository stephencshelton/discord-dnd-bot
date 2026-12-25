// Pure, RPG-system-agnostic core logic for the discord-dnd-bridge Foundry VTT
// module. Intentionally references zero Foundry globals so it can be unit-tested
// directly in Node.

export const MODULE_ID = "discord-dnd-bridge";

/**
 * Returns true iff the Foundry user is a GM and either syncUserName is blank
 * (allowing any connected GM client to sync) or user.name matches the trimmed
 * syncUserName exactly. Gating sync on a dedicated GM username (e.g.
 * "discord-bridge") prevents human GM browsers on public HTTPS from polling a
 * cluster-internal bridgeUrl.
 *
 * @param {object|null|undefined} user
 * @param {string} [syncUserName]
 * @returns {boolean}
 */
export function shouldSyncForUser(user, syncUserName = "") {
  if (user?.isGM !== true) return false;
  const target = typeof syncUserName === "string" ? syncUserName.trim() : "";
  if (!target) return true;
  return user.name === target;
}

// Cap the per-actor idempotency key ring buffer so flag storage stays bounded
// across long campaigns while still deduplicating any replayed outbox delivery.
export const MAX_APPLIED_IDEMPOTENCY_KEYS = 200;

// Matches vtt.MaxPortraitImageBytes (5 MiB) on POST /api/vtt/v1/portraits so
// oversized Foundry actor avatars are skipped client-side before base64 encoding.
export const MAX_PORTRAIT_BYTES = 5 * 1024 * 1024;

const SYNCABLE_PORTRAIT_EXTENSIONS = new Set([".png", ".jpg", ".jpeg", ".webp"]);

/**
 * Returns true when imgUrl points to a raster avatar (.png, .jpg, .jpeg, .webp)
 * suitable for syncing as a multimodal /art reference portrait. Rejects empty
 * strings, Foundry default silhouettes (mystery-man), and SVG files.
 *
 * @param {string|null|undefined} imgUrl
 * @returns {boolean}
 */
export function isSyncablePortraitUrl(imgUrl) {
  if (typeof imgUrl !== "string") return false;
  const trimmed = imgUrl.trim();
  if (trimmed === "") return false;

  const withoutQuery = trimmed.split(/[?#]/, 1)[0].toLowerCase();
  if (withoutQuery === "" || withoutQuery.includes("mystery-man") || withoutQuery.endsWith(".svg")) {
    return false;
  }
  const dotIdx = withoutQuery.lastIndexOf(".");
  if (dotIdx < 0) return false;
  return SYNCABLE_PORTRAIT_EXTENSIONS.has(withoutQuery.slice(dotIdx));
}

/**
 * Encodes a Uint8Array or ArrayBuffer as a standard base64 string without
 * relying on Node-only APIs in Foundry's browser runtime.
 *
 * @param {Uint8Array|ArrayBuffer} input
 * @returns {string}
 */
export function bytesToBase64(input) {
  const bytes = input instanceof Uint8Array ? input : new Uint8Array(input);
  if (typeof globalThis.Buffer === "function") {
    return globalThis.Buffer.from(bytes.buffer, bytes.byteOffset, bytes.byteLength).toString("base64");
  }
  const chunkSize = 0x8000;
  let binary = "";
  for (let i = 0; i < bytes.length; i += chunkSize) {
    const slice = bytes.subarray(i, i + chunkSize);
    binary += String.fromCharCode(...slice);
  }
  return globalThis.btoa(binary);
}

/**
 * Builds the JSON request payload for POST /api/vtt/v1/portraits from a
 * Foundry actor and its fetched avatar bytes. Throws on missing actor identity,
 * empty image bytes, or payloads exceeding MAX_PORTRAIT_BYTES.
 *
 * @param {object} actor
 * @param {Uint8Array|ArrayBuffer} imageBytes
 * @param {string} [sha256Hex]
 * @returns {{ external_actor_id: string, actor_name: string, image_b64: string, content_sha256?: string }}
 */
export function buildPortraitSyncPayload(actor, imageBytes, sha256Hex = "") {
  const actorId = String(actor?.id ?? actor?._id ?? "").trim();
  const actorName = String(actor?.name ?? "").trim();
  if (!actorId) {
    throw new Error("actor.id is required for portrait sync");
  }
  if (!actorName) {
    throw new Error("actor.name is required for portrait sync");
  }
  const bytes = imageBytes instanceof Uint8Array ? imageBytes : new Uint8Array(imageBytes || 0);
  if (bytes.byteLength === 0) {
    throw new Error("portrait image bytes are empty");
  }
  if (bytes.byteLength > MAX_PORTRAIT_BYTES) {
    throw new Error(`portrait image exceeds ${MAX_PORTRAIT_BYTES} bytes (${bytes.byteLength})`);
  }
  const payload = {
    external_actor_id: actorId,
    actor_name: actorName,
    image_b64: bytesToBase64(bytes),
  };
  const cleanHash = typeof sha256Hex === "string" ? sha256Hex.trim().toLowerCase() : "";
  if (cleanHash !== "") {
    payload.content_sha256 = cleanHash;
  }
  return payload;
}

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

const COMPENDIUM_UUID_PREFIX = "Compendium.";

// Standard tabletop coin aliases mapped to canonical short denominations used
// by PF2e's actor.inventory.addCoins / removeCoins API.
const COIN_KEY_ALIASES = {
  pp: "pp",
  platinum: "pp",
  plat: "pp",
  gp: "gp",
  gold: "gp",
  sp: "sp",
  silver: "sp",
  cp: "cp",
  copper: "cp",
};

const STANDARD_COIN_KEYS = ["pp", "gp", "sp", "cp"];

function normalizeCoinKey(rawKey) {
  const lower = String(rawKey ?? "").trim().toLowerCase();
  return COIN_KEY_ALIASES[lower] || "";
}

function addUniqueStatus(list, seenLower, raw) {
  const trimmed = String(raw ?? "").trim();
  if (trimmed === "") return;
  const lower = trimmed.toLowerCase();
  if (seenLower.has(lower)) return;
  seenLower.add(lower);
  list.push(trimmed);
}

function isPlainObject(v) {
  return v !== null && typeof v === "object" && !Array.isArray(v);
}

/**
 * Returns true when ref is a non-empty Foundry Compendium document UUID
 * (e.g. "Compendium.pack.items.Item.abc123").
 *
 * @param {unknown} ref
 * @returns {boolean}
 */
export function isCompendiumUuid(ref) {
  if (typeof ref !== "string") return false;
  const trimmed = ref.trim();
  return (
    trimmed.length > COMPENDIUM_UUID_PREFIX.length &&
    trimmed.startsWith(COMPENDIUM_UUID_PREFIX)
  );
}

function getCompendiumUuid(primaryRef, payload) {
  if (isCompendiumUuid(primaryRef)) {
    return primaryRef.trim();
  }
  const metaUuid = isPlainObject(payload?.metadata)
    ? payload.metadata.compendium_uuid
    : undefined;
  if (isCompendiumUuid(metaUuid)) {
    return metaUuid.trim();
  }
  return "";
}

function isFoundryDocumentOfType(doc, expectedDocumentName) {
  if (!doc || typeof doc !== "object") return false;
  if (typeof doc.documentName === "string" && doc.documentName !== "") {
    return doc.documentName === expectedDocumentName;
  }
  return typeof doc.toObject === "function";
}

function cloneCompendiumDocumentData(doc, compendiumUuid) {
  const raw = typeof doc.toObject === "function" ? doc.toObject() : doc;
  // Deep-clone so stamping provenance or quantity never mutates the source
  // compendium document or a caller-owned test fixture.
  const cloned =
    typeof structuredClone === "function"
      ? structuredClone(raw)
      : JSON.parse(JSON.stringify(raw));
  delete cloned._id;

  // Stamp both Foundry's _stats.compendiumSource and our module flag so
  // subsequent stackable grants and status removals recognize the document
  // across Foundry v12-v14 without relying on system-specific fields.
  cloned._stats = {
    ...(isPlainObject(cloned._stats) ? cloned._stats : {}),
    compendiumSource: compendiumUuid,
  };
  const existingFlags = isPlainObject(cloned.flags) ? cloned.flags : {};
  const existingModFlags = isPlainObject(existingFlags[MODULE_ID])
    ? existingFlags[MODULE_ID]
    : {};
  cloned.flags = {
    ...existingFlags,
    [MODULE_ID]: {
      ...existingModFlags,
      compendiumSource: compendiumUuid,
    },
  };
  return cloned;
}

function getDocumentCompendiumSource(doc) {
  const candidates = [
    doc?._stats?.compendiumSource,
    getModuleFlags(doc).compendiumSource,
    doc?.flags?.core?.sourceId,
  ];
  for (const candidate of candidates) {
    if (typeof candidate === "string" && candidate.trim() !== "") {
      return candidate.trim();
    }
  }
  return "";
}

function applyItemQuantity(itemData, quantity) {
  const system = isPlainObject(itemData.system) ? { ...itemData.system } : {};
  if (isPlainObject(system.quantity) && isFiniteNumber(system.quantity.value)) {
    system.quantity = { ...system.quantity, value: quantity };
  } else {
    system.quantity = quantity;
  }
  itemData.system = system;
}

function emitWarn(opts, message, err) {
  const warnFn =
    typeof opts?.warn === "function"
      ? opts.warn
      : typeof opts?.logger?.warn === "function"
        ? opts.logger.warn.bind(opts.logger)
        : console.warn.bind(console);
  if (err !== undefined) {
    warnFn(message, err);
  } else {
    warnFn(message);
  }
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
  const qty = item?.system?.quantity;
  return isFiniteNumber(qty) || (isPlainObject(qty) && isFiniteNumber(qty.value));
}

function buildItemQuantityUpdate(item, nextQty) {
  const qty = item?.system?.quantity;
  const field =
    isPlainObject(qty) && isFiniteNumber(qty.value)
      ? "system.quantity.value"
      : "system.quantity";
  return {
    _id: String(item.id ?? item._id),
    [field]: nextQty,
  };
}

function getItemCurrencyKey(item) {
  const key = getModuleFlags(item).currencyKey;
  return typeof key === "string" && key.trim() !== "" ? key.trim() : "";
}

function findMatchingOwnedItems(items, itemName, itemRef) {
  const lowerName = String(itemName ?? "").trim().toLowerCase();
  const trimmedRef = String(itemRef ?? "").trim();
  const lowerRef = trimmedRef.toLowerCase();
  return items.filter((it) => {
    if (getItemCurrencyKey(it) !== "") return false;
    if (trimmedRef !== "") {
      const modRef = String(getModuleFlags(it).itemRef ?? "").trim().toLowerCase();
      if (modRef !== "" && modRef === lowerRef) return true;
      const compSource = getDocumentCompendiumSource(it);
      if (compSource !== "" && compSource.toLowerCase() === lowerRef) return true;
    }
    if (lowerName !== "" && String(it?.name ?? "").trim().toLowerCase() === lowerName) {
      return true;
    }
    return false;
  });
}

function sumItemQuantities(items) {
  let total = 0;
  for (const it of items) {
    const q = extractItemQuantity(it);
    if (q > 0) total += q;
  }
  return total;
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
  const actorType = String(actorLike?.type ?? "").trim();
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
  const inventoryCoins = actorLike?.inventory?.coins;
  if (isPlainObject(inventoryCoins)) {
    // PF2e exposes a Coins object on actor.inventory.coins with numeric
    // pp/gp/sp/cp fields (which may live on the prototype as getters).
    for (const coinKey of STANDARD_COIN_KEYS) {
      if (isFiniteNumber(inventoryCoins[coinKey])) {
        currencies[coinKey] = toInt(inventoryCoins[coinKey]);
      }
    }
    for (const [k, raw] of Object.entries(inventoryCoins)) {
      const norm = normalizeCoinKey(k);
      if (norm === "" || Object.prototype.hasOwnProperty.call(currencies, norm)) {
        continue;
      }
      if (isFiniteNumber(raw)) {
        currencies[norm] = toInt(raw);
      } else if (isPlainObject(raw) && isFiniteNumber(raw.value)) {
        currencies[norm] = toInt(raw.value);
      }
    }
  }
  for (const curSource of [system.currency, system.currencies]) {
    if (!isPlainObject(curSource)) continue;
    for (const [k, raw] of Object.entries(curSource)) {
      if (Object.prototype.hasOwnProperty.call(currencies, k)) continue;
      if (isFiniteNumber(raw)) {
        currencies[k] = toInt(raw);
      } else if (isPlainObject(raw) && isFiniteNumber(raw.value)) {
        currencies[k] = toInt(raw.value);
      }
    }
  }

  const taggedItemCurrencies = {};
  const conditionItems = [];
  const inventory = [];
  for (const item of toArray(actorLike?.items)) {
    if (String(item?.type ?? "").trim().toLowerCase() === "condition") {
      conditionItems.push(item);
      continue;
    }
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
  if (
    isPlainObject(system.attributes?.hp) &&
    isFiniteNumber(system.attributes.hp.temp) &&
    toInt(system.attributes.hp.temp) > 0 &&
    !Object.prototype.hasOwnProperty.call(meters, "temp_hp")
  ) {
    meters.temp_hp = toInt(system.attributes.hp.temp);
  }
  if (!Object.prototype.hasOwnProperty.call(meters, "level")) {
    const rawLevel = system.details?.level;
    if (isFiniteNumber(rawLevel)) {
      meters.level = toInt(rawLevel);
    } else if (isPlainObject(rawLevel) && isFiniteNumber(rawLevel.value)) {
      meters.level = toInt(rawLevel.value);
    }
  }
  if (isPlainObject(moduleFlags.meters)) {
    for (const [k, raw] of Object.entries(moduleFlags.meters)) {
      if (isFiniteNumber(raw)) {
        meters[k] = toInt(raw);
      }
    }
  }

  // 4. Statuses (actor.statuses, PF2e actor.conditions.active + condition items,
  // active effects, and flag statuses, deduplicated case-insensitively).
  const statuses = [];
  const seenStatuses = new Set();
  for (const s of toArray(actorLike?.statuses)) {
    addUniqueStatus(statuses, seenStatuses, s);
  }
  for (const cond of toArray(actorLike?.conditions?.active)) {
    if (cond?.active === false || cond?.system?.active === false) continue;
    addUniqueStatus(statuses, seenStatuses, cond?.slug ?? cond?.system?.slug ?? cond?.name);
  }
  for (const cond of conditionItems) {
    if (cond?.active === false || cond?.system?.active === false) continue;
    addUniqueStatus(statuses, seenStatuses, cond?.slug ?? cond?.system?.slug ?? cond?.name);
  }
  for (const ef of toArray(actorLike?.effects)) {
    if (ef?.disabled === true) continue;
    const efStatuses = toArray(ef?.statuses);
    if (efStatuses.length > 0) {
      for (const s of efStatuses) {
        addUniqueStatus(statuses, seenStatuses, s);
      }
    } else {
      addUniqueStatus(statuses, seenStatuses, ef?.name ?? ef?.label);
    }
  }
  for (const s of toArray(moduleFlags.statuses)) {
    addUniqueStatus(statuses, seenStatuses, s);
  }

  const snapshot = {
    external_actor_id: externalActorID,
    name,
    actor_type: actorType,
    stats,
    currencies,
    inventory,
    meters,
    statuses,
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
 * @param {{ uuid: string, doc: object }} [opts.resolvedCompendium]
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
  const effects = toArray(actorLike.effects);
  const payload = isPlainObject(mutation.payload) ? mutation.payload : {};
  const defaultItemType =
    typeof opts.defaultItemType === "string" && opts.defaultItemType.trim() !== ""
      ? opts.defaultItemType.trim()
      : "item";
  const knownStatusIds = new Set(toArray(opts.knownStatusIds).map(String));
  const resolvedCompendium = isPlainObject(opts.resolvedCompendium)
    ? opts.resolvedCompendium
    : null;

  const actorUpdate = {
    [`flags.${MODULE_ID}.appliedIdempotencyKeys`]: appendIdempotencyKey(
      appliedKeys,
      idempotencyKey
    ),
  };
  const itemCreates = [];
  const itemUpdates = [];
  const itemDeletes = [];
  const effectCreates = [];
  const effectDeletes = [];
  let statusToggle = null;
  let coinAdjustment = null;
  let conditionAction = null;
  let useItemAction = null;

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

      // Prefer PF2e's inventory coin helpers when present for standard coin
      // denominations so coin-breaking and treasure-item accounting stay native.
      const inventory = actorLike?.inventory;
      const coinKey = normalizeCoinKey(currencyKey);
      if (coinKey !== "" && inventory) {
        if (delta > 0 && typeof inventory.addCoins === "function") {
          coinAdjustment = {
            op: "add",
            coinKey,
            amount: delta,
            currencyKey,
          };
          break;
        }
        if (delta < 0 && typeof inventory.removeCoins === "function") {
          coinAdjustment = {
            op: "remove",
            coinKey,
            amount: -delta,
            currencyKey,
          };
          break;
        }
      }

      const currencyContainers = [
        { prefix: "system.currency", obj: system.currency },
        { prefix: "system.currencies", obj: system.currencies },
      ];
      let matchedCurrency = false;
      for (const { prefix, obj } of currencyContainers) {
        if (!isPlainObject(obj)) continue;
        const rawCur = obj[currencyKey];
        if (isFiniteNumber(rawCur)) {
          const current = toInt(rawCur);
          const next = current + delta;
          if (next < 0) {
            throw new Error(`insufficient ${currencyKey} balance (have ${current}, delta ${delta})`);
          }
          actorUpdate[`${prefix}.${currencyKey}`] = next;
          matchedCurrency = true;
          break;
        }
        if (isPlainObject(rawCur) && isFiniteNumber(rawCur.value)) {
          const current = toInt(rawCur.value);
          const next = current + delta;
          if (next < 0) {
            throw new Error(`insufficient ${currencyKey} balance (have ${current}, delta ${delta})`);
          }
          actorUpdate[`${prefix}.${currencyKey}.value`] = next;
          matchedCurrency = true;
          break;
        }
      }
      if (matchedCurrency) {
        break;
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
      const compendiumUuid = getCompendiumUuid(payload.item_ref, payload);
      const rawName = String(payload.name ?? "").trim();
      const itemName = rawName || compendiumUuid;
      if (itemName === "") {
        throw new Error("payload.name is required for grant_item");
      }
      const quantity = parsePositiveQuantity(payload.quantity, 1);

      if (
        compendiumUuid !== "" &&
        resolvedCompendium &&
        resolvedCompendium.uuid === compendiumUuid &&
        resolvedCompendium.doc
      ) {
        const itemData = cloneCompendiumDocumentData(
          resolvedCompendium.doc,
          compendiumUuid
        );
        const resolvedName = String(itemData.name ?? "").trim() || itemName;
        itemData.name = resolvedName;

        const lowerResolvedName = resolvedName.toLowerCase();
        const existing =
          items.find(
            (it) =>
              getItemCurrencyKey(it) === "" &&
              getDocumentCompendiumSource(it) === compendiumUuid &&
              hasNumericItemQuantity(it)
          ) ||
          items.find(
            (it) =>
              getItemCurrencyKey(it) === "" &&
              String(it?.name ?? "").trim().toLowerCase() === lowerResolvedName &&
              hasNumericItemQuantity(it)
          );

        if (existing) {
          const nextQty = extractItemQuantity(existing) + quantity;
          itemUpdates.push(buildItemQuantityUpdate(existing, nextQty));
        } else {
          applyItemQuantity(itemData, quantity);
          itemCreates.push(itemData);
        }
        break;
      }

      const lowerName = itemName.toLowerCase();
      const existing = items.find(
        (it) =>
          getItemCurrencyKey(it) === "" &&
          String(it?.name ?? "").trim().toLowerCase() === lowerName &&
          hasNumericItemQuantity(it)
      );

      if (existing) {
        const nextQty = extractItemQuantity(existing) + quantity;
        itemUpdates.push(buildItemQuantityUpdate(existing, nextQty));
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

    case "use_item": {
      const itemName = String(payload.name ?? "").trim();
      const itemRef = String(payload.item_ref ?? "").trim();
      if (itemName === "" && itemRef === "") {
        throw new Error("payload.name or payload.item_ref is required for use_item");
      }
      const quantity = parsePositiveQuantity(payload.quantity, 1);
      const matching = findMatchingOwnedItems(items, itemName, itemRef);
      const label = itemName || itemRef;
      if (matching.length === 0) {
        throw new Error(`insufficient item quantity: ${label} not found`);
      }
      const currentQty = sumItemQuantities(matching);
      if (currentQty < quantity) {
        throw new Error(
          `insufficient item quantity: have ${currentQty} of ${label}, need ${quantity}`
        );
      }
      useItemAction = {
        name: itemName,
        itemRef,
        quantity,
      };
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

    case "apply_status":
    case "remove_status": {
      const compendiumUuid = getCompendiumUuid(payload.status, payload);
      const rawStatus = String(payload.status ?? "").trim();
      const status = rawStatus || compendiumUuid;
      if (status === "") {
        throw new Error(`payload.status is required for ${mutation.kind}`);
      }
      // Support remove_status kind, protocol payload.remove (boolean), and explicit active: false.
      const remove =
        mutation.kind === "remove_status" ||
        Boolean(payload.remove) ||
        payload.active === false;

      if (compendiumUuid !== "" && remove) {
        let resolvedName = "";
        if (
          resolvedCompendium &&
          resolvedCompendium.uuid === compendiumUuid &&
          resolvedCompendium.doc
        ) {
          const rawDoc =
            typeof resolvedCompendium.doc.toObject === "function"
              ? resolvedCompendium.doc.toObject()
              : resolvedCompendium.doc;
          resolvedName = String(resolvedCompendium.doc.name ?? rawDoc?.name ?? "")
            .trim()
            .toLowerCase();
        }

        const matchedIds = new Set();
        for (const ef of effects) {
          const efId = String(ef?.id ?? ef?._id ?? "").trim();
          if (efId === "") continue;
          const source = getDocumentCompendiumSource(ef);
          const efName = String(ef?.name ?? "").trim().toLowerCase();
          if (
            source === compendiumUuid ||
            (resolvedName !== "" && efName === resolvedName)
          ) {
            matchedIds.add(efId);
          }
        }
        for (const id of matchedIds) {
          effectDeletes.push(id);
        }

        // Also clean any fallback status flag if the effect was previously
        // applied while its compendium pack was unavailable.
        const currentFlagStatuses = toArray(moduleFlags.statuses)
          .map((s) => String(s ?? "").trim())
          .filter((s) => s !== "");
        if (
          currentFlagStatuses.includes(status) ||
          currentFlagStatuses.includes(compendiumUuid)
        ) {
          const nextStatuses = currentFlagStatuses.filter(
            (s) => s !== status && s !== compendiumUuid
          );
          actorUpdate[`flags.${MODULE_ID}.statuses`] = nextStatuses;
        }

        // If no embedded compendium ActiveEffect matched, symmetrically clear a
        // PF2e condition or toggleStatusEffect fallback.
        if (effectDeletes.length === 0) {
          if (typeof actorLike.toggleCondition === "function") {
            conditionAction = { op: "toggle", slug: status.toLowerCase(), active: false };
          } else if (
            typeof actorLike.toggleStatusEffect === "function" &&
            knownStatusIds.has(status)
          ) {
            statusToggle = { status, active: false };
          }
        }
        break;
      }

      if (
        compendiumUuid !== "" &&
        !remove &&
        resolvedCompendium &&
        resolvedCompendium.uuid === compendiumUuid &&
        resolvedCompendium.doc
      ) {
        const effectData = cloneCompendiumDocumentData(
          resolvedCompendium.doc,
          compendiumUuid
        );
        const effectNameLower = String(effectData.name ?? "").trim().toLowerCase();
        const alreadyPresent = effects.some((ef) => {
          if (getDocumentCompendiumSource(ef) === compendiumUuid) return true;
          if (
            effectNameLower !== "" &&
            String(ef?.name ?? "").trim().toLowerCase() === effectNameLower
          ) {
            return true;
          }
          return false;
        });

        if (!alreadyPresent) {
          effectCreates.push(effectData);
        }
        break;
      }

      const rawStacks = payload.value ?? payload.stacks;
      const stacks =
        isFiniteNumber(rawStacks) && toInt(rawStacks) > 1 ? toInt(rawStacks) : null;

      if (typeof actorLike.toggleCondition === "function") {
        const slug = status.toLowerCase();
        if (!remove && stacks !== null && typeof actorLike.increaseCondition === "function") {
          conditionAction = { op: "increase", slug, value: stacks };
        } else {
          conditionAction = { op: "toggle", slug, active: !remove };
        }
      } else if (typeof actorLike.toggleStatusEffect === "function" && knownStatusIds.has(status)) {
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
    effectCreates,
    effectDeletes,
    statusToggle,
    coinAdjustment,
    conditionAction,
    useItemAction,
  };
}

/**
 * Applies a protocol mutation to a Foundry Actor (or compatible mock).
 * Embedded item / effect / status operations run before recording the
 * idempotency key in actor flags so a failed operation is never marked as
 * applied.
 *
 * @param {object} actor
 * @param {object} mutation
 * @param {object} [opts]
 * @param {string} [opts.defaultItemType]
 * @param {Iterable<string>} [opts.knownStatusIds]
 * @param {(uuid: string) => Promise<object|null>|object|null} [opts.resolveUuid]
 * @param {(message: string, err?: unknown) => void} [opts.warn]
 * @returns {Promise<{ skipped: boolean, reason?: string, plan?: object }>}
 */
export async function applyMutation(actor, mutation, opts = {}) {
  if (!actor) {
    throw new Error("actor is required");
  }
  if (!isPlainObject(mutation)) {
    throw new Error("mutation must be an object");
  }

  const idempotencyKey = String(mutation.idempotency_key ?? "").trim();
  if (idempotencyKey === "") {
    throw new Error("mutation.idempotency_key is required");
  }

  // Short-circuit duplicate idempotency keys before attempting any async
  // compendium lookups so replayed outbox deliveries stay side-effect free.
  const appliedKeys = toArray(getModuleFlags(actor).appliedIdempotencyKeys);
  if (appliedKeys.includes(idempotencyKey)) {
    return { skipped: true, reason: "already_applied" };
  }

  let resolvedCompendium = opts.resolvedCompendium ?? null;
  const payload = isPlainObject(mutation.payload) ? mutation.payload : {};

  if (!resolvedCompendium && typeof opts.resolveUuid === "function") {
    if (mutation.kind === "grant_item") {
      const compendiumUuid = getCompendiumUuid(payload.item_ref, payload);
      if (compendiumUuid !== "") {
        try {
          const doc = await opts.resolveUuid(compendiumUuid);
          if (!doc) {
            emitWarn(
              opts,
              `[${MODULE_ID}] Compendium item ${compendiumUuid} could not be resolved; falling back to generic item.`
            );
          } else if (!isFoundryDocumentOfType(doc, "Item")) {
            emitWarn(
              opts,
              `[${MODULE_ID}] Compendium UUID ${compendiumUuid} resolved to ${String(doc.documentName ?? "unknown")} instead of Item; falling back to generic item.`
            );
          } else {
            resolvedCompendium = { uuid: compendiumUuid, doc };
          }
        } catch (err) {
          emitWarn(
            opts,
            `[${MODULE_ID}] Failed to resolve compendium item ${compendiumUuid}; falling back to generic item.`,
            err
          );
        }
      }
    } else if (mutation.kind === "apply_status" || mutation.kind === "remove_status") {
      const compendiumUuid = getCompendiumUuid(payload.status, payload);
      if (compendiumUuid !== "") {
        const remove =
          mutation.kind === "remove_status" ||
          Boolean(payload.remove) ||
          payload.active === false;
        try {
          const doc = await opts.resolveUuid(compendiumUuid);
          if (!doc) {
            if (!remove) {
              emitWarn(
                opts,
                `[${MODULE_ID}] Compendium ActiveEffect ${compendiumUuid} could not be resolved; falling back to status toggle/flag.`
              );
            }
          } else if (!isFoundryDocumentOfType(doc, "ActiveEffect")) {
            emitWarn(
              opts,
              `[${MODULE_ID}] Compendium UUID ${compendiumUuid} resolved to ${String(doc.documentName ?? "unknown")} instead of ActiveEffect; falling back to status toggle/flag.`
            );
          } else {
            resolvedCompendium = { uuid: compendiumUuid, doc };
          }
        } catch (err) {
          emitWarn(
            opts,
            `[${MODULE_ID}] Failed to resolve compendium ActiveEffect ${compendiumUuid}; falling back to status toggle/flag.`,
            err
          );
        }
      }
    }
  }

  const plan = planMutation(actor, mutation, {
    ...opts,
    resolvedCompendium,
  });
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
  if (plan.effectCreates.length > 0) {
    await actor.createEmbeddedDocuments("ActiveEffect", plan.effectCreates);
  }
  if (plan.effectDeletes.length > 0) {
    await actor.deleteEmbeddedDocuments("ActiveEffect", plan.effectDeletes);
  }
  if (plan.coinAdjustment) {
    const { op, coinKey, amount, currencyKey } = plan.coinAdjustment;
    if (op === "add") {
      await actor.inventory.addCoins({ [coinKey]: amount });
    } else {
      const removed = await actor.inventory.removeCoins({ [coinKey]: amount });
      if (removed === false) {
        throw new Error(
          `insufficient ${currencyKey} balance (failed to remove ${amount} ${coinKey})`
        );
      }
    }
  }
  if (plan.conditionAction) {
    if (plan.conditionAction.op === "increase") {
      await actor.increaseCondition(plan.conditionAction.slug, {
        value: plan.conditionAction.value,
      });
    } else {
      await actor.toggleCondition(plan.conditionAction.slug, {
        active: plan.conditionAction.active,
      });
    }
  }
  if (plan.statusToggle) {
    await actor.toggleStatusEffect(plan.statusToggle.status, {
      active: plan.statusToggle.active,
    });
  }
  if (plan.useItemAction) {
    const { name: useName, itemRef: useRef, quantity: useQty } = plan.useItemAction;
    const getCurrentMatching = () =>
      findMatchingOwnedItems(toArray(actor.items), useName, useRef);
    const initialTotal = sumItemQuantities(getCurrentMatching());
    const targetTotal = Math.max(0, initialTotal - useQty);

    for (let used = 0; used < useQty; used++) {
      const currentMatching = getCurrentMatching();
      const item =
        currentMatching.find((it) => extractItemQuantity(it) > 0) || currentMatching[0];
      if (!item) break;
      if (typeof item.consume === "function") {
        // PF2e/Foundry item.consume() can throw in headless browser sessions
        // (e.g. missing UI/dialog/canvas context); catch and fall through to
        // the manual quantity-decrement / delete fallback below.
        try {
          await item.consume();
        } catch (err) {
          emitWarn(
            opts,
            `[${MODULE_ID}] item.consume() failed for ${String(item.name ?? item.id ?? useName ?? useRef)}; falling back to manual quantity decrement.`,
            err
          );
          break;
        }
      } else if (typeof item.use === "function") {
        try {
          await item.use({ createMessage: false });
        } catch (err) {
          emitWarn(
            opts,
            `[${MODULE_ID}] item.use() failed for ${String(item.name ?? item.id ?? useName ?? useRef)}; falling back to manual quantity decrement.`,
            err
          );
          break;
        }
      } else {
        break;
      }
    }

    // Only apply manual quantity decrement / delete fallback for whatever
    // quantity item.consume() / item.use() did not already deduct, preventing
    // double-decrement on PF2e consumables while still decrementing generic items.
    let remainingToDecrement = sumItemQuantities(getCurrentMatching()) - targetTotal;
    if (remainingToDecrement > 0) {
      const fallbackUpdates = [];
      const fallbackDeletes = [];
      for (const it of getCurrentMatching()) {
        if (remainingToDecrement <= 0) break;
        const q = extractItemQuantity(it);
        if (q <= 0) continue;
        const take = Math.min(q, remainingToDecrement);
        const nextQty = q - take;
        remainingToDecrement -= take;
        if (nextQty <= 0) {
          fallbackDeletes.push(String(it.id ?? it._id));
        } else {
          fallbackUpdates.push(buildItemQuantityUpdate(it, nextQty));
        }
      }
      if (fallbackUpdates.length > 0) {
        await actor.updateEmbeddedDocuments("Item", fallbackUpdates);
      }
      if (fallbackDeletes.length > 0) {
        await actor.deleteEmbeddedDocuments("Item", fallbackDeletes);
      }
    }
  }
  if (Object.keys(plan.actorUpdate).length > 0) {
    await actor.update(plan.actorUpdate);
  }

  return { skipped: false, plan };
}
