import test from "node:test";
import assert from "node:assert/strict";
import { noteDeleteRequest, noteSaveRequest } from "../src/note-request.mjs";

test("new notes use POST collection route", () => {
  assert.deepEqual(noteSaveRequest(null), { path: "/api/notes", method: "POST" });
});

test("existing notes use encoded item route", () => {
  assert.deepEqual(noteSaveRequest({ id: "note/with space" }), {
    path: "/api/notes/note%2Fwith%20space",
    method: "PUT",
  });
});

test("note deletion uses the encoded item route and explicit confirmation", () => {
  assert.deepEqual(noteDeleteRequest({ id: "note/with space" }), {
    path: "/api/notes/note%2Fwith%20space",
    method: "DELETE",
    body: JSON.stringify({ confirm: true }),
  });
});
