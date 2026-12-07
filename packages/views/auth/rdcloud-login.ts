import {
  createGoogleOAuthState,
  type GoogleOAuthStateMetadata,
} from "./google-oauth-state";
import { createPkcePair } from "./pkce";

/** The public half of the operator's srdcloud unified-auth config, as
 *  published by /api/config. The client secret never reaches the browser. */
export interface RdcloudAuthorizeConfig {
  clientId: string;
  authUrl: string;
  redirectUri: string;
}

/**
 * Start the srdcloud authorization-code redirect — shared by the login page
 * and the expired-session banner so both legs carry identical wire behavior:
 *
 * - PKCE S256 mirrors the vendor desktop client; the verifier stays in the
 *   single-use sessionStorage state record and only its challenge travels in
 *   the authorize URL;
 * - the vendor is not OIDC, so no scope is sent (the desktop authorize leg
 *   omits it too);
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
  const state = createGoogleOAuthState({
    ...metadata,
    codeVerifier: pkce.verifier,
  });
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