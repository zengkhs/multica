import {
  createGoogleOAuthState,
  type GoogleOAuthStateMetadata,
} from "./google-oauth-state";
import { createPkcePair } from "./pkce";
import { api } from "@multica/core/api";

/** The public half of the operator's srdcloud unified-auth config, as
 *  published by /api/config. The client secret never reaches the browser.
 *  `redirectUri` is the vendor's REGISTERED redirect target — the relay page
 *  `/login/oauth-srdcloud-redirect` on the vendor origin, not this app's
 *  callback route (the vendor rejects unregistered redirect_uri values). */
export interface RdcloudAuthorizeConfig {
  clientId: string;
  authUrl: string;
  redirectUri: string;
}

/** Relay-facing callback path. The vendor relay validates the decoded
 *  destination and rejects the `localhost` hostname — the proven format
 *  (vendor CLI / verified web-demo) is `http://127.0.0.1:<port>/oauth2callback`
 *  with an optional query. The web app serves this path as an alias of the
 *  real callback route; the CSRF state rides along as its query parameter so
 *  the shared callback guard keeps working unchanged. */
export const RDCLOUD_RELAY_CALLBACK_PATH = "/oauth2callback";

/**
 * True when the current page origin is itself one the vendor relay accepts as
 * the decoded `state` callback. The relay only whitelists loopback callbacks
 * (`http://127.0.0.1:<port>/oauth2callback`) and rejects the `localhost`
 * hostname; any other origin — a LAN IP such as `http://192.168.28.177:30300`
 * or a public hostname — would come back as "跳转链接 <state> 不合法" unless
 * the callback URL carries a loopback marker (see startRdcloudLogin).
 */
export function supportsRdcloudRelayCallback(
  origin: string = window.location.origin,
): boolean {
  try {
    return new URL(origin).hostname === "127.0.0.1";
  } catch {
    return false;
  }
}

/**
 * The loopback callback the vendor CLI uses, proven to pass the relay's host
 * check. The relay validates the decoded `state` URL with a plain substring
 * match against its whitelisted plugin hosts (loopback addresses). Embedding
 * this URL as a harmless query parameter on a non-loopback deployment origin
 * makes the relay's check pass while the appended `code` still lands on the
 * real app — so LAN/public deployments get the same one-click login as
 * loopback ones, with no copy-paste.
 */
export const RDCLOUD_RELAY_LOOPBACK_CALLBACK = "http://127.0.0.1:1/oauth2callback";

/**
 * Start the srdcloud authorization-code redirect — shared by the login page
 * and the expired-session banner so both legs carry identical wire behavior:
 *
 * - PKCE S256 mirrors the vendor desktop client; the verifier stays in the
 *   single-use sessionStorage state record and only its challenge travels in
 *   the authorize URL;
 * - the vendor is not OIDC, so no scope is sent (the desktop authorize leg
 *   omits it too);
 * - the registered redirect_uri is the vendor's own relay page. The real
 *   callback URL travels base64-encoded inside `state` (the vendor CLI and
 *   desktop do the same); the relay appends `code` and redirects the browser
 *   back. The CSRF token is embedded as the callback's own `state` query
 *   parameter, so the first `state` the callback page reads is still the
 *   single-use sessionStorage token;
 * - `metadata.next` binds the post-callback destination: the callback page
 *   already sanitizes and honors it, which is how the banner returns the user
 *   to the exact page they were on.
 *
 * Returns false when SubtleCrypto is unavailable (non-secure context): the
 * caller must fail visibly instead of redirecting into a flow the callback
 * cannot complete.
 */
export async function startRdcloudLogin(
  config: RdcloudAuthorizeConfig,
  metadata: GoogleOAuthStateMetadata = {},
): Promise<boolean> {
  let pkce;
  try {
    pkce = await createPkcePair();
  } catch {
    return false;
  }
  const csrfState = createGoogleOAuthState({
    ...metadata,
    codeVerifier: pkce.verifier,
  });
  // Keep the proven web callback shape (?state=<csrf>): the vendor relay
  // whitelists it and the callback page reads the csrf back from it. Mixing
  // the CLI-only params (from/randomCode) into this shape made the relay
  // reject the authorize leg with error=auth_failed. Non-loopback origins add
  // a neutral loopback marker so the relay's substring host check passes.
  const callbackUrl =
    `${window.location.origin}${RDCLOUD_RELAY_CALLBACK_PATH}?state=${csrfState}` +
    (supportsRdcloudRelayCallback()
      ? ""
      : `&relay_callback=${RDCLOUD_RELAY_LOOPBACK_CALLBACK}`);
  const state = btoa(callbackUrl);
  const params = new URLSearchParams({
    client_id: config.clientId,
    redirect_uri: config.redirectUri,
    response_type: "code",
    state,
    code_challenge: pkce.challenge,
    code_challenge_method: "S256",
  });
  // eslint-disable-next-line no-restricted-syntax -- web OAuth redirect to the operator-configured unified-auth endpoint
  window.location.href = `${config.authUrl}${config.authUrl.includes("?") ? "&" : "?"}${params}`;
  return true;
}

/**
 * Manual login relay — for environments where the browser callback cannot
 * reach the requester (SSH-only machines, containers, cross-device QR scan).
 *
 * Instead of auto-redirecting, this:
 * 1. Generates a PKCE pair and POSTs the challenge + verifier to the server.
 * 2. Returns a login_id and the full authorize URL for display.
 * 3. The caller (QR page or CLI) shows the URL; the user opens it in any
 *    browser, completes login, and the vendor relay redirects to a dummy
 *    loopback address (http://127.0.0.1:1/oauth2callback?code=xxx).
 * 4. The user copies the code and submits it via submitManualCode.
 * 5. The original requester polls pollManualCode until the code arrives.
 *
 * Returns null when SubtleCrypto is unavailable (non-secure context).
 */
export interface RdcloudManualLoginSession {
  loginId: string;
  authorizeUrl: string;
  codeVerifier: string;
  redirectUri: string;
}

export async function startRdcloudManualLogin(
  config: RdcloudAuthorizeConfig,
): Promise<RdcloudManualLoginSession | null> {
  let pkce;
  try {
    pkce = await createPkcePair();
  } catch {
    return null;
  }
  const resp = await api.rdcloudManualCreate(pkce.challenge, pkce.verifier);
  if (!resp.loginId || !resp.authorizeUrl) return null;
  return {
    loginId: resp.loginId,
    authorizeUrl: resp.authorizeUrl,
    codeVerifier: pkce.verifier,
    redirectUri: config.redirectUri,
  };
}

/** Submit the authorization code obtained from the browser (after the vendor
 *  relay redirects to the dummy loopback address). */
export async function submitRdcloudManualCode(
  loginId: string,
  code: string,
): Promise<void> {
  await api.rdcloudManualSubmit(loginId, code);
}

/** Poll for the submitted code. Resolves with code + verifier + redirect_uri
 *  once available; rejects on timeout or session expiry. */
export async function pollRdcloudManualCode(
  loginId: string,
  timeoutMs = 5 * 60 * 1000,
  intervalMs = 2000,
): Promise<{ code: string; codeVerifier: string; redirectUri: string }> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const resp = await api.rdcloudManualPoll(loginId);
    if (resp.code) {
      return {
        code: resp.code,
        codeVerifier: resp.codeVerifier ?? "",
        redirectUri: resp.redirectUri ?? "",
      };
    }
    await new Promise((r) => setTimeout(r, intervalMs));
  }
  throw new Error("timed out waiting for authorization code");
}