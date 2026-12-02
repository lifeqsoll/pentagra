export async function flushNoteBeforeSwitch({ pending, clearTimer, save }) {
  if (!pending) return true;
  clearTimer();
  return (await save()) !== false;
}

export function isCurrentNoteSelection(savedSelection, currentSelection, savedNoteID, currentNoteID) {
  return savedSelection === currentSelection && savedNoteID === currentNoteID;
}
