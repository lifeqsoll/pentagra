export async function flushNoteBeforeSwitch({ pending, clearTimer, save }) {
  if (!pending) return true;
  clearTimer();
  return (await save()) !== false;
}

export function isCurrentNoteSelection(savedSelection, currentSelection, savedNoteID, currentNoteID) {
  return savedSelection === currentSelection && savedNoteID === currentNoteID;
}

export async function runSerializedNoteSave({ previous, isCurrent, isAlreadySaved, save }) {
  if (previous) await previous;
  if (!isCurrent() || isAlreadySaved()) return true;
  return save();
}

export function applyForCurrentNoteSelection({ savedSelection, currentSelection, savedNoteID, currentNoteID, apply }) {
  if (!isCurrentNoteSelection(savedSelection, currentSelection, savedNoteID, currentNoteID)) return false;
  apply();
  return true;
}
