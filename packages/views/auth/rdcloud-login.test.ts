// @vitest-environment jsdom

import { webcrypto } from "node:crypto";
import { beforeEach, describe, expect, it } from "vitest";
import {
  consumeGoogleOAuthState,
  peekGoogleOAuthState,
} from "./google-oauth-state";
import { startRdcloudLogin, type RdcloudAuthorizeConfig } from "./rdcloud-login";

const config: RdcloudAuthorizeConfig = {
  clientId: "multica-web",
  authUrl: "https://srdcloud.example.com/login/oauth/authorize",
  redirectUri: "https://multica.example.com/auth/callback",
};

beforeEach(() => {
  // jsdom ships getRandomValues but not SubtleCrypto; borrow Node's so the
  // S256 challenge can be verified against an independent implementation.
  if (!globalThis.crypto.subtle) {
    Object.defineProperty(globalThis.crypto, "subtle", {
      configurable: true,
      value: webcrypto.subtle,
    });
  }
  sessionStorage.clear();
  // jsdom cannot navigate; a plain href sink captures the redirect target.
  Object.defineProperty(window, "location", {
    configurable: true,
    writable: true,
    value: { href: "http://localhost:3000/login" },
  });
});

async function s256(verifier: string): Promise<string> {
  return Buffer.from(
    await webcrypto.subtle.digest("SHA-256", new TextEncoder().encode(verifier)),
  ).toString("base64url");
}

describe("startRdcloudLogin", () => {
  it("redirects with PKCE S256, an opaque state and no scope", async () => {
    expect(await startRdcloudLogin(config)).toBe(true);

    const url = new URL(window.location.href);
    expect(`${url.origin}${url.pathname}`).toBe(config.authUrl);
    expect(url.searchParams.get("client_id")).toBe(config.clientId);
    expect(url.searchParams.get("redirect_uri")).toBe(config.redirectUri);
    expect(url.searchParams.get("response_type")).toBe("code");
    expect(url.searchParams.get("code_challenge_method")).toBe("S256");
    // The vendor is not OIDC: the desktop authorize leg sends no scope.
    expect(url.searchParams.has("scope")).toBe(false);

    // Only the challenge travels; the verifier stays bound to the state record.
    const state = url.searchParams.get("state");
    expect(state).toMatch(/^[0-9a-f]{48}$/);
    const stored = peekGoogleOAuthState(state);
    expect(stored?.codeVerifier).toMatch(/^[A-Za-z0-9\-_]{43}$/);
    expect(url.searchParams.get("code_challenge")).toBe(
      await s256(stored!.codeVerifier!),
    );
    expect(url.searchParams.has("code_verifier")).toBe(false);
  });

  it("binds next to the single-use state record for the callback return", async () => {
    const next = "/acme/issues?tab=open#top";
    expect(await startRdcloudLogin(config, { next })).toBe(true);

    const state = new URL(window.location.href).searchParams.get("state");
    expect(peekGoogleOAuthState(state)?.next).toBe(next);
    // Single use: the callback consumes it, a replay finds nothing.
    expect(consumeGoogleOAuthState(state)?.next).toBe(next);
    expect(consumeGoogleOAuthState(state)).toBeNull();
  });

  it("appends parameters when the authorize URL already carries a query", async () => {
    expect(
      await startRdcloudLogin({ ...config, authUrl: `${config.authUrl}?tenant=abc` }),
    ).toBe(true);
    expect(window.location.href).toContain("?tenant=abc&client_id=");
  });

  it("fails visibly without redirecting when SubtleCrypto is unavailable", async () => {
    Object.defineProperty(globalThis.crypto, "subtle", {
      configurable: true,
      value: undefined,
    });
    try {
      expect(await startRdcloudLogin(config)).toBe(false);
      expect(window.location.href).toBe("http://localhost:3000/login");
      // No half-started flow may linger in storage.
      expect(sessionStorage.getItem("multica_google_oauth_states")).toBeNull();
    } finally {
      Object.defineProperty(globalThis.crypto, "subtle", {
        configurable: true,
        value: webcrypto.subtle,
      });
    }
  });
});