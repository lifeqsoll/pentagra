import test from "node:test";
import assert from "node:assert/strict";
import { noteDeleteRequest, noteSaveRequest } from "../src/note-request.mjs";
import { flushNoteBeforeSwitch, isCurrentNoteSelection } from "../src/note-lifecycle.mjs";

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

test("note selection waits for a pending autosave before changing the editor", async () => {
	const events = [];
	let finishSave;
	const save = new Promise((resolve) => { finishSave = resolve; });
	const switching = flushNoteBeforeSwitch({
		pending: true,
		clearTimer: () => events.push("timer-cleared"),
		save: async () => { events.push("save-started"); await save; events.push("save-finished"); },
	});
	events.push("selection-requested");
	assert.deepEqual(events, ["timer-cleared", "save-started", "selection-requested"]);
	finishSave();
	await switching;
	assert.deepEqual(events, ["timer-cleared", "save-started", "selection-requested", "save-finished"]);
});

test("late save responses cannot replace a different selected note", () => {
	assert.equal(isCurrentNoteSelection(4, 5, "note-a", "note-b"), false);
	assert.equal(isCurrentNoteSelection(5, 5, "note-b", "note-b"), true);
	assert.equal(isCurrentNoteSelection(5, 5, "", ""), true);
});

test("serialized note saves reuse the ID created by the preceding POST", async () => {
  const { runSerializedNoteSave } = await import("../src/note-lifecycle.mjs");
  let releaseFirst;
  const previous = new Promise((resolve) => { releaseFirst = resolve; });
  const noteState = { note: null };
  const requests = [];
  const next = runSerializedNoteSave({
    previous,
    isCurrent: () => true,
    isAlreadySaved: () => false,
    save: () => requests.push(noteState.note?.id ? "PUT" : "POST"),
  });
  noteState.note = { id: "created-note" };
  releaseFirst();
  await next;
  assert.deepEqual(requests, ["PUT"]);
});

test("serialized note saves skip a revision already persisted by the preceding save", async () => {
  const { runSerializedNoteSave } = await import("../src/note-lifecycle.mjs");
  let calls = 0;
  await runSerializedNoteSave({
    previous: Promise.resolve(),
    isCurrent: () => true,
    isAlreadySaved: () => true,
    save: () => { calls += 1; },
  });
  assert.equal(calls, 0);
});

test("late attachment responses do not update a newly selected note", async () => {
  const { applyForCurrentNoteSelection } = await import("../src/note-lifecycle.mjs");
  let rendered = "note-b";
  const applied = applyForCurrentNoteSelection({
    savedSelection: 4,
    currentSelection: 5,
    savedNoteID: "note-a",
    currentNoteID: "note-b",
    apply: () => { rendered = "stale-note-a"; },
  });
  assert.equal(applied, false);
  assert.equal(rendered, "note-b");
});
