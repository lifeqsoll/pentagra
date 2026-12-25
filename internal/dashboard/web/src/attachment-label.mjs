export function attachmentDigestLabel(digest) {
  if (typeof digest !== "string" || digest.length === 0) return "SHA-256 unavailable";
  return digest.slice(0, 16);
}
