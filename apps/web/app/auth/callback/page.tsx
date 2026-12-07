"use client";

import { Suspense, useMemo } from "react";
import { useAuthStore } from "@multica/core/auth";
import { api } from "@multica/core/api";
import {
  OAuthCallbackContent,
  type OAuthCallbackProvider,
} from "../_shared/oauth-callback-content";

function GoogleCallback() {
  const loginWithGoogle = useAuthStore((s) => s.loginWithGoogle);
  // Memoized: the shared content's exchange effect keys on this descriptor,
  // and a fresh object every render would re-enter it.
  const provider = useMemo<OAuthCallbackProvider>(
    () => ({
      variant: "google",
      callbackPath: "/auth/callback",
      label: "Google",
      loginWithProvider: loginWithGoogle,
      exchangeCode: (code, redirectUri) => api.googleLogin(code, redirectUri),
    }),
    [loginWithGoogle],
  );
  return <OAuthCallbackContent provider={provider} />;
}

export default function CallbackPage() {
  return (
    <Suspense fallback={null}>
      <GoogleCallback />
    </Suspense>
  );
}