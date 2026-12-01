export function noteSaveRequest(note) {
  if (note?.id) {
    return { path: `/api/notes/${encodeURIComponent(note.id)}`, method: "PUT" };
  }
  return { path: "/api/notes", method: "POST" };
}

export function noteDeleteRequest(note) {
  if (!note?.id) throw new Error("A saved note is required before deletion");
  return {
    path: `/api/notes/${encodeURIComponent(note.id)}`,
    method: "DELETE",
    body: JSON.stringify({ confirm: true }),
  };
}
