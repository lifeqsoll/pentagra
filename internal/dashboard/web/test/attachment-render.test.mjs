import test from "node:test";
import assert from "node:assert/strict";
import { attachmentDigestLabel } from "../src/attachment-label.mjs";

test("attachment metadata lists explain when digest was not read", () => {
  assert.equal(attachmentDigestLabel(""), "SHA-256 unavailable");
});

test("attachment metadata lists show a short available digest", () => {
  assert.equal(attachmentDigestLabel("0123456789abcdef0123456789abcdef"), "0123456789abcdef");
});
