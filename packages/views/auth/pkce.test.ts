import { describe, it, expect, beforeAll } from "vitest";
import { webcrypto } from "node:crypto";
import { createPkcePair } from "./pkce";

beforeAll(() => {
  // jsdom ships getRandomValues but not SubtleCrypto; borrow Node's so the
  // S256 challenge can be verified against an independent implementation.
  if (!globalThis.crypto.subtle) {
    Object.defineProperty(globalThis.crypto, "subtle", {
      configurable: true,
      value: webcrypto.subtle,
    });
  }
});

describe("createPkcePair", () => {
  it("produces an RFC 7636 verifier and its S256 challenge", async () => {
    const { verifier, challenge } = await createPkcePair();
    // 32 random bytes → 43 base64url chars, unreserved set only.
    expect(verifier).toMatch(/^[A-Za-z0-9\-_]{43}$/);
    const expected = Buffer.from(
      await webcrypto.subtle.digest(
        "SHA-256",
        new TextEncoder().encode(verifier),
      ),
    ).toString("base64url");
    expect(challenge).toBe(expected);
  });

  it("generates a fresh pair per call", async () => {
    const a = await createPkcePair();
    const b = await createPkcePair();
    expect(a.verifier).not.toBe(b.verifier);
    expect(a.challenge).not.toBe(b.challenge);
  });

  it("computes the same S256 challenge without SubtleCrypto (plain-HTTP origins)", async () => {
    // node:crypto's webcrypto IS globalThis.crypto, so keep a direct handle
    // on the native subtle before the override blinds it.
    const nativeSubtle = webcrypto.subtle;
    Object.defineProperty(globalThis.crypto, "subtle", {
      configurable: true,
      value: undefined,
    });
    try {
      const { verifier, challenge } = await createPkcePair();
      expect(verifier).toMatch(/^[A-Za-z0-9\-_]{43}$/);
      // The pure-JS fallback must match the native digest bit-for-bit.
      const expected = Buffer.from(
        await nativeSubtle.digest(
          "SHA-256",
          new TextEncoder().encode(verifier),
        ),
      ).toString("base64url");
      expect(challenge).toBe(expected);
    } finally {
      Object.defineProperty(globalThis.crypto, "subtle", {
        configurable: true,
        value: nativeSubtle,
      });
    }
  });
});