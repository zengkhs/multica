// @vitest-environment jsdom

import { webcrypto } from "node:crypto";
import { beforeEach, describe, expect, it } from "vitest";
import {
  consumeGoogleOAuthState,
  peekGoogleOAuthState,
} from "./google-oauth-state";
import { startRdcloudLogin, supportsRdcloudRelayCallback, type RdcloudAuthorizeConfig } from "./rdcloud-login";

const config: RdcloudAuthorizeConfig = {
  clientId: "multica-web",
  authUrl: "https://srdcloud.example.com/login/oauth/authorize",
  redirectUri: "https://srdcloud.example.com/login/oauth-srdcloud-redirect",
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
  // The vendor relay rejects the localhost hostname, so the real flow runs
  // on the 127.0.0.1 origin; mirror that here.
  Object.defineProperty(window, "location", {
    configurable: true,
    writable: true,
    value: {
      href: "http://127.0.0.1:3000/login",
      origin: "http://127.0.0.1:3000",
    },
  });
});

/** The vendor relay carries the real callback base64-encoded inside `state`;
 *  the CSRF token rides as the callback's own query parameter. */
function decodeRelayState(): { callbackUrl: string; csrfState: string } {
  const blob = new URL(window.location.href).searchParams.get("state")!;
  const callbackUrl = Buffer.from(blob, "base64").toString("utf8");
  const csrfState = new URL(callbackUrl).searchParams.get("state")!;
  return { callbackUrl, csrfState };
}

async function s256(verifier: string): Promise<string> {
  return Buffer.from(
    await webcrypto.subtle.digest("SHA-256", new TextEncoder().encode(verifier)),
  ).toString("base64url");
}

describe("startRdcloudLogin", () => {
  it("redirects with PKCE S256, a relay-encoded state and no scope", async () => {
    expect(await startRdcloudLogin(config)).toBe(true);

    const url = new URL(window.location.href);
    expect(`${url.origin}${url.pathname}`).toBe(config.authUrl);
    expect(url.searchParams.get("client_id")).toBe(config.clientId);
    // The registered redirect_uri is the vendor relay, passed through verbatim.
    expect(url.searchParams.get("redirect_uri")).toBe(config.redirectUri);
    expect(url.searchParams.get("response_type")).toBe("code");
    expect(url.searchParams.get("code_challenge_method")).toBe("S256");
    // The vendor is not OIDC: the desktop authorize leg sends no scope.
    expect(url.searchParams.has("scope")).toBe(false);

    // state = base64(callback URL carrying the single-use CSRF token).
    // The proven web shape: /oauth2callback?state=<csrf> only; adding the
    // CLI-only from/randomCode params made the vendor relay reject the leg.
    const { callbackUrl, csrfState } = decodeRelayState();
    const cb = new URL(callbackUrl);
    expect(`${cb.origin}${cb.pathname}`).toBe(
      "http://127.0.0.1:3000/oauth2callback",
    );
    expect(cb.searchParams.get("state")).toBe(csrfState);
    expect(cb.searchParams.get("from")).toBeNull();
    expect(cb.searchParams.get("randomCode")).toBeNull();
    expect(csrfState).toMatch(/^[0-9a-f]{48}$/);

    // Only the challenge travels; the verifier stays bound to the state record.
    const stored = peekGoogleOAuthState(csrfState);
    expect(stored?.codeVerifier).toMatch(/^[A-Za-z0-9\-_]{43}$/);
    expect(url.searchParams.get("code_challenge")).toBe(
      await s256(stored!.codeVerifier!),
    );
    expect(url.searchParams.has("code_verifier")).toBe(false);
  });

  it("binds next to the single-use state record for the callback return", async () => {
    const next = "/acme/issues?tab=open#top";
    expect(await startRdcloudLogin(config, { next })).toBe(true);

    const { csrfState } = decodeRelayState();
    expect(peekGoogleOAuthState(csrfState)?.next).toBe(next);
    // Single use: the callback consumes it, a replay finds nothing.
    expect(consumeGoogleOAuthState(csrfState)?.next).toBe(next);
    expect(consumeGoogleOAuthState(csrfState)).toBeNull();
  });

  it("appends parameters when the authorize URL already carries a query", async () => {
    expect(
      await startRdcloudLogin({ ...config, authUrl: `${config.authUrl}?tenant=abc` }),
    ).toBe(true);
    expect(window.location.href).toContain("?tenant=abc&client_id=");
  });

  it("still redirects with a correct S256 challenge when SubtleCrypto is unavailable", async () => {
    // Plain-HTTP origins (the manual-login target scenario) have no
    // crypto.subtle; the pure-JS fallback must keep the flow working.
    // node:crypto's webcrypto IS globalThis.crypto, so keep a direct handle
    // on the native subtle before the override blinds it.
    const nativeSubtle = webcrypto.subtle;
    Object.defineProperty(globalThis.crypto, "subtle", {
      configurable: true,
      value: undefined,
    });
    try {
      expect(await startRdcloudLogin(config)).toBe(true);

      const { csrfState } = decodeRelayState();
      const stored = peekGoogleOAuthState(csrfState);
      expect(stored?.codeVerifier).toMatch(/^[A-Za-z0-9\-_]{43}$/);
      const url = new URL(window.location.href);
      const expectedChallenge = Buffer.from(
        await nativeSubtle.digest(
          "SHA-256",
          new TextEncoder().encode(stored!.codeVerifier!),
        ),
      ).toString("base64url");
      expect(url.searchParams.get("code_challenge")).toBe(expectedChallenge);
    } finally {
      Object.defineProperty(globalThis.crypto, "subtle", {
        configurable: true,
        value: nativeSubtle,
      });
    }
  });
});

describe("supportsRdcloudRelayCallback", () => {
  it("accepts only the loopback-IP origin the vendor relay allows", () => {
    expect(supportsRdcloudRelayCallback("http://127.0.0.1:3000")).toBe(true);
    // The relay rejects the localhost hostname and every non-loopback host
    // (LAN IPs, public domains) unless the callback carries the marker.
    expect(supportsRdcloudRelayCallback("http://localhost:3000")).toBe(false);
    expect(supportsRdcloudRelayCallback("http://[::1]:3000")).toBe(false);
    expect(supportsRdcloudRelayCallback("http://192.168.28.177:30300")).toBe(false);
    expect(supportsRdcloudRelayCallback("https://app.example.com")).toBe(false);
    expect(supportsRdcloudRelayCallback("not a url")).toBe(false);
  });

  it("keeps the relay flow automatic on non-loopback origins via a loopback marker", async () => {
    Object.defineProperty(window, "location", {
      configurable: true,
      writable: true,
      value: {
        href: "http://192.168.28.177:30300/login",
        origin: "http://192.168.28.177:30300",
      },
    });
    expect(await startRdcloudLogin(config)).toBe(true);

    // The authorize leg still points at the vendor relay with PKCE + state.
    const url = new URL(window.location.href);
    expect(`${url.origin}${url.pathname}`).toBe(config.authUrl);
    const blob = url.searchParams.get("state")!;
    const callbackUrl = Buffer.from(blob, "base64").toString("utf8");
    const cb = new URL(callbackUrl);
    // `code` still lands on the real app origin, so the callback completes
    // with no copy-paste; the embedded loopback callback satisfies the
    // relay's substring host check.
    expect(`${cb.origin}${cb.pathname}`).toBe(
      "http://192.168.28.177:30300/oauth2callback",
    );
    expect(cb.searchParams.get("state")).toMatch(/^[0-9a-f]{48}$/);
    expect(callbackUrl).toContain("http://127.0.0.1:1/oauth2callback");
  });

  it("does not add the marker on a loopback origin", async () => {
    expect(await startRdcloudLogin(config)).toBe(true);
    const url = new URL(window.location.href);
    const callbackUrl = Buffer.from(
      url.searchParams.get("state")!,
      "base64",
    ).toString("utf8");
    expect(callbackUrl).not.toContain("relay_callback");
  });
});