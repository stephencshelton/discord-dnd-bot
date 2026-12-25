import test from "node:test";
import assert from "node:assert/strict";

import {
  MAX_PORTRAIT_BYTES,
  buildPortraitSyncPayload,
  bytesToBase64,
  isSyncablePortraitUrl,
} from "../scripts/core.js";

test("isSyncablePortraitUrl rejects empty, non-string, mystery-man, and SVG URLs", () => {
  assert.equal(isSyncablePortraitUrl(""), false);
  assert.equal(isSyncablePortraitUrl("   "), false);
  assert.equal(isSyncablePortraitUrl(null), false);
  assert.equal(isSyncablePortraitUrl(undefined), false);
  assert.equal(isSyncablePortraitUrl("icons/svg/mystery-man.svg"), false);
  assert.equal(isSyncablePortraitUrl("icons/svg/mystery-man-alt.png"), false);
  assert.equal(isSyncablePortraitUrl("worlds/starfall/avatars/hero.svg"), false);
  assert.equal(isSyncablePortraitUrl("worlds/starfall/avatars/hero.SVG?v=2"), false);
  assert.equal(isSyncablePortraitUrl("worlds/starfall/avatars/hero.gif"), false);
  assert.equal(isSyncablePortraitUrl("worlds/starfall/avatars/noext"), false);
});

test("isSyncablePortraitUrl accepts PNG, JPG, JPEG, and WebP URLs case-insensitively with query params", () => {
  assert.equal(isSyncablePortraitUrl("worlds/starfall/avatars/valeros.png"), true);
  assert.equal(isSyncablePortraitUrl("worlds/starfall/avatars/valeros.PNG?v=123"), true);
  assert.equal(isSyncablePortraitUrl("worlds/starfall/avatars/kyra.jpg?t=42#top"), true);
  assert.equal(isSyncablePortraitUrl("worlds/starfall/avatars/kyra.JPEG"), true);
  assert.equal(isSyncablePortraitUrl("https://assets.example.com/tokens/merisiel.webp?cache=1"), true);
});

test("buildPortraitSyncPayload encodes bytes to base64 and includes optional content_sha256", () => {
  const bytes = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
  const payload = buildPortraitSyncPayload(
    { id: "Actor.1", name: "Valeros" },
    bytes,
    "ABCDEF0123456789"
  );

  assert.equal(payload.external_actor_id, "Actor.1");
  assert.equal(payload.actor_name, "Valeros");
  assert.equal(payload.image_b64, bytesToBase64(bytes));
  assert.equal(payload.image_b64, Buffer.from(bytes).toString("base64"));
  assert.equal(payload.content_sha256, "abcdef0123456789");

  const withoutHash = buildPortraitSyncPayload({ _id: "Actor.2", name: "Kyra" }, bytes);
  assert.equal(withoutHash.external_actor_id, "Actor.2");
  assert.equal("content_sha256" in withoutHash, false);
});

test("buildPortraitSyncPayload rejects missing identity, empty bytes, and >5 MiB images", () => {
  const bytes = new Uint8Array([1, 2, 3]);
  assert.throws(() => buildPortraitSyncPayload({ name: "Valeros" }, bytes), /actor\.id/);
  assert.throws(() => buildPortraitSyncPayload({ id: "Actor.1" }, bytes), /actor\.name/);
  assert.throws(() => buildPortraitSyncPayload({ id: "Actor.1", name: "Valeros" }, new Uint8Array(0)), /empty/);
  assert.throws(
    () => buildPortraitSyncPayload({ id: "Actor.1", name: "Valeros" }, new Uint8Array(MAX_PORTRAIT_BYTES + 1)),
    /exceeds/
  );
});
