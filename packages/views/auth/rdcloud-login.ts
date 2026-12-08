import {
  createGoogleOAuthState,
  type GoogleOAuthStateMetadata,
} from "./google-oauth-state";
import { createPkcePair } from "./pkce";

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
  // reject the authorize leg with error=auth_failed.
  const callbackUrl = `${window.location.origin}${RDCLOUD_RELAY_CALLBACK_PATH}?state=${csrfState}`;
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