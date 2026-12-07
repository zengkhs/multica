/**
 * PKCE (RFC 7636) S256 pair for the srdcloud authorize leg. The vendor's own
 * desktop client (CodeFreeSpace srdcloud-authentication) sends
 * code_challenge_method=S256 and replays the verifier on the code exchange,
 * so the web flow mirrors it. The verifier never travels in the URL: it is
 * bound to the single-use OAuth state record in sessionStorage and replayed
 * by the callback through POST /auth/rdcloud.
 */
export interface PkcePair {
  verifier: string;
  challenge: string;
}

function base64UrlEncode(bytes: Uint8Array): string {
  let binary = "";
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

export async function createPkcePair(): Promise<PkcePair> {
  // 32 random bytes → 43 base64url chars, inside the RFC 7636 43..128 range
  // and the unreserved character set.
  const bytes = new Uint8Array(32);
  globalThis.crypto.getRandomValues(bytes);
  const verifier = base64UrlEncode(bytes);
  const digest = await globalThis.crypto.subtle.digest(
    "SHA-256",
    new TextEncoder().encode(verifier),
  );
  return { verifier, challenge: base64UrlEncode(new Uint8Array(digest)) };
}