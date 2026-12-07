"use client";

import { Suspense, useMemo } from "react";
import { useAuthStore } from "@multica/core/auth";
import { api } from "@multica/core/api";
import {
  OAuthCallbackContent,
  type OAuthCallbackProvider,
} from "../../_shared/oauth-callback-content";

/**
 * srdcloud (研发云) unified-auth callback. The state guard, single-use code
 * exchange and the web / CLI / Desktop branches are shared with Google — see
 * ../../_shared/oauth-callback-content.
 */
function RdcloudCallback() {
  const loginWithRdcloud = useAuthStore((s) => s.loginWithRdcloud);
  // Memoized: the shared content's exchange effect keys on this descriptor,
  // and a fresh object every render would re-enter it.
  const provider = useMemo<OAuthCallbackProvider>(
    () => ({
      variant: "rdcloud",
      callbackPath: "/auth/rdcloud/callback",
      label: "srdcloud",
      loginWithProvider: loginWithRdcloud,
      exchangeCode: (code, redirectUri, codeVerifier) => {
        // Keep the two-argument contract when no PKCE verifier is bound.
        const args: [] | [string] = codeVerifier ? [codeVerifier] : [];
        return api.rdcloudLogin(code, redirectUri, ...args);
      },
    }),
    [loginWithRdcloud],
  );
  return <OAuthCallbackContent provider={provider} />;
}

export default function RdcloudCallbackPage() {
  return (
    <Suspense fallback={null}>
      <RdcloudCallback />
    </Suspense>
  );
}