"use client";

import { useEffect, useRef, useState } from "react";
import { useSearchParams, useRouter } from "next/navigation";
import { useQueryClient } from "@tanstack/react-query";
import { sanitizeNextUrl } from "@multica/core/auth";
import { useConfigStore } from "@multica/core/config";
import { workspaceKeys } from "@multica/core/workspace/queries";
import { paths, resolvePostAuthDestination } from "@multica/core/paths";
import { api } from "@multica/core/api";
import type { User } from "@multica/core/types";
import { createLogger } from "@multica/core/logger";
import {
  CliAuthorizeCard,
  validateCliCallback,
  redirectToCliCallback,
  peekGoogleOAuthState,
  consumeGoogleOAuthState,
  buildDesktopCallbackUrl,
} from "@multica/views/auth";
import {
  Card,
  CardHeader,
  CardTitle,
  CardDescription,
  CardContent,
} from "@multica/ui/components/ui/card";
import { Button } from "@multica/ui/components/ui/button";
import { useT } from "@multica/views/i18n";
import { Loader2 } from "@multica/ui/icons";
import { CliCallbackError } from "@/features/auth/cli-callback-error";
import { setLoggedInCookie } from "@/features/auth/auth-cookie";
import { callbackErrorFrom, type CallbackError } from "./callback-error";

const authLogger = createLogger("auth.callback");

/**
 * The authorization-code callback is identical for every SSO provider: verify
 * the single-use CSRF state, exchange the code once, then branch into the web,
 * CLI or Desktop handoff. Only the provider's endpoints and the wording of two
 * provider-specific diagnoses differ, so the whole flow lives here once and
 * each route supplies a descriptor. Duplicating it per provider would mean
 * every future fix to the state/redirect guards has to be applied twice.
 */
export interface OAuthCallbackProvider {
  /** Selects the provider-specific wording for shared error codes. */
  variant: "google" | "rdcloud";
  /** Route path this callback is served at; becomes the OAuth redirect_uri
   *  unless the provider supplies resolveRedirectUri. */
  callbackPath: string;
  /** Resolves the redirect_uri the authorize leg actually used. srdcloud's
   *  registered redirect_uri is the vendor relay page, not this route, and
   *  the token exchange must repeat it verbatim. `null` means the config is
   *  still loading — the effect retries when configStatus changes. */
  resolveRedirectUri?: () => string | null;
  /** Provider name used in log messages. */
  label: string;
  /** Browser-session login (normal web flow). */
  loginWithProvider: (
    code: string,
    redirectUri: string,
    codeVerifier?: string,
  ) => Promise<User>;
  /** Bare code→token exchange (CLI and Desktop flows). */
  exchangeCode: (
    code: string,
    redirectUri: string,
    codeVerifier?: string,
  ) => Promise<{ token: string; user: User }>;
}

interface PendingCliAuth {
  token: string;
  email: string;
  callbackUrl: string;
  cliState: string;
}

interface DesktopHandoffState {
  token: string;
  nonce?: string;
}

export function OAuthCallbackContent({
  provider,
}: {
  provider: OAuthCallbackProvider;
}) {
  const { t } = useT("auth");
  const router = useRouter();
  const searchParams = useSearchParams();
  const qc = useQueryClient();
  const allowPrivateCliCallback = useConfigStore(
    (s) => s.allowPrivateCliCallback,
  );
  const configStatus = useConfigStore((s) => s.configStatus);
  const [error, setError] = useState<CallbackError | null>(null);
  const [desktopHandoff, setDesktopHandoff] =
    useState<DesktopHandoffState | null>(null);
  const [pendingCliAuth, setPendingCliAuth] = useState<PendingCliAuth | null>(
    null,
  );
  const [cliAuthorizing, setCliAuthorizing] = useState(false);
  // Single-use OAuth codes must only be exchanged once even if React StrictMode
  // re-invokes mount effects in development.
  const exchangedCodeRef = useRef<string | null>(null);

  useEffect(() => {
    const code = searchParams.get("code");
    const errorParam = searchParams.get("error");
    if (errorParam) {
      authLogger.warn(
        `${provider.label} OAuth returned an error parameter`,
        errorParam,
      );
      setError(
        errorParam === "access_denied"
          ? { kind: "access_denied" }
          : { kind: "login_failed" },
      );
      return;
    }

    if (!code) {
      setError({ kind: "missing_code" });
      return;
    }

    if (exchangedCodeRef.current === code) {
      return;
    }

    const stateParam = searchParams.get("state");
    const peeked = peekGoogleOAuthState(stateParam);
    if (!peeked) {
      exchangedCodeRef.current = code;
      authLogger.warn(
        `${provider.label} OAuth callback rejected due to missing or mismatched state`,
      );
      setError({ kind: "invalid_state" });
      return;
    }

    if (
      peeked.cliCallback &&
      !validateCliCallback(peeked.cliCallback, {
        allowPrivateIps: allowPrivateCliCallback,
      }) &&
      (configStatus === "idle" || configStatus === "loading") &&
      validateCliCallback(peeked.cliCallback, { allowPrivateIps: true })
    ) {
      return;
    }

    // Resolve the authorize leg's redirect_uri before marking the code as
    // exchanged: a null (config still loading) must retry, not burn the code.
    const redirectUri = provider.resolveRedirectUri
      ? provider.resolveRedirectUri()
      : `${window.location.origin}${provider.callbackPath}`;
    if (redirectUri === null) return;

    exchangedCodeRef.current = code;

    const oauthState = consumeGoogleOAuthState(stateParam);
    if (!oauthState) {
      authLogger.warn(
        `${provider.label} OAuth callback state could not be consumed`,
      );
      setError({ kind: "invalid_state" });
      return;
    }

    const isDesktop = oauthState.platform === "desktop";
    const desktopNonce = oauthState.desktopNonce;
    const nextUrl = sanitizeNextUrl(oauthState.next ?? null);
    const cliCallback = oauthState.cliCallback ?? null;
    const cliState = oauthState.cliState ?? "";
    // PKCE: the srdcloud authorize leg binds a verifier to this state record.
    // Google never sets it; the spread keeps those calls two-argument.
    const verifierArgs: [] | [string] = oauthState.codeVerifier
      ? [oauthState.codeVerifier]
      : [];

    if (
      cliCallback !== null &&
      !validateCliCallback(cliCallback, {
        allowPrivateIps: allowPrivateCliCallback,
      })
    ) {
      setError({ kind: "invalid_cli_callback" });
      return;
    }

    if (cliCallback) {
      // CLI login flow: exchange the code for a JWT, then require explicit
      // user confirmation showing the callback host before redirecting.
      provider
        .exchangeCode(code, redirectUri, ...verifierArgs)
        .then(({ token, user }) => {
          setPendingCliAuth({
            token,
            email: user?.email ?? "",
            callbackUrl: cliCallback,
            cliState,
          });
        })
        .catch((err) => {
          authLogger.error(
            `CLI ${provider.label} OAuth callback failed`,
            err,
          );
          setError(callbackErrorFrom(err));
        });
    } else if (isDesktop) {
      // Desktop flow: exchange code for token, then redirect via deep link
      provider
        .exchangeCode(code, redirectUri, ...verifierArgs)
        .then(({ token }) => {
          setDesktopHandoff({ token, nonce: desktopNonce });
          window.location.href = buildDesktopCallbackUrl(token, desktopNonce);
        })
        .catch((err) => {
          authLogger.error(
            `Desktop ${provider.label} OAuth callback failed`,
            err,
          );
          setError(callbackErrorFrom(err));
        });
    } else {
      // Normal web flow
      provider
        .loginWithProvider(code, redirectUri, ...verifierArgs)
        .then(async (loggedInUser) => {
          const wsList = await api.listWorkspaces();
          qc.setQueryData(workspaceKeys.list(), wsList);
          const onboarded = loggedInUser.onboarded_at != null;

          // 1. nextUrl wins: a `next=/invite/<id>` always survives the OAuth
          //    round-trip — the user clicked a specific link and we should
          //    honor exactly that destination.
          if (nextUrl) {
            router.push(nextUrl);
            return;
          }

          // 2. Un-onboarded users may have pending invitations on their
          //    email even when no `next=` was carried (came from a fresh
          //    login instead of clicking the email link, or `state` was lost
          //    across the round-trip). Look them up by email and route to the
          //    batch /invitations page if any. Already-onboarded users skip
          //    this lookup — their new invites surface in the sidebar
          //    dropdown, not as a forced wall.
          if (!onboarded) {
            try {
              const invites = await api.listMyInvitations();
              if (invites.length > 0) {
                qc.setQueryData(workspaceKeys.myInvitations(), invites);
                router.push(paths.invitations());
                return;
              }
            } catch {
              // Network blip on the invite lookup is non-fatal — fall through
              // to the normal post-auth destination so the user isn't stuck
              // on a blank callback screen. Worst case they land on
              // /onboarding and the sidebar will surface invites later.
            }
          }

          // 3. Default: hand off to the resolver (onboarding for first-timers,
          //    first workspace for returning users, /workspaces/new for
          //    onboarded users with zero workspaces). Source-attribution
          //    backfill for onboarded users with no recorded source is
          //    handled by `<SourceBackfillModal />` inside the dashboard
          //    shell — not a route detour, so we route straight to dest.
          router.push(resolvePostAuthDestination(wsList, onboarded));
        })
        .catch((err) => {
          authLogger.error(`Web ${provider.label} OAuth callback failed`, err);
          setError(callbackErrorFrom(err));
        });
    }
  }, [searchParams, provider, router, qc, allowPrivateCliCallback, configStatus]);

  const errorDescription = (() => {
    if (!error) return null;
    switch (error.kind) {
      case "invalid_cli_callback":
        return null;
      case "invalid_state":
        return t(($) => $.web.callback.invalid_state);
      case "raw":
        return error.text;
      case "missing_code":
        return t(($) => $.web.callback.missing_code);
      case "access_denied":
        return t(($) => $.web.callback.access_denied);
      case "login_failed":
        return t(($) => $.web.callback.login_failed);
      case "account_disabled":
        return t(($) => $.web.callback.account_disabled);
      case "signup_prohibited":
        return t(($) => $.web.callback.signup_prohibited);
      case "email_not_allowed":
        return t(($) => $.web.callback.email_not_allowed);
      case "google_account_no_email":
        return t(($) => $.web.callback.google_account_no_email);
      case "rdcloud_account_no_email":
        return t(($) => $.web.callback.rdcloud_account_no_email);
      case "oauth_code_invalid":
        // Both providers emit this code; only the wording names the provider.
        return provider.variant === "rdcloud"
          ? t(($) => $.web.callback.rdcloud_oauth_code_invalid)
          : t(($) => $.web.callback.oauth_code_invalid);
    }
  })();

  if (pendingCliAuth) {
    return (
      <CliAuthorizeCard
        email={pendingCliAuth.email}
        callbackUrl={pendingCliAuth.callbackUrl}
        loading={cliAuthorizing}
        onAuthorize={() => {
          setCliAuthorizing(true);
          setLoggedInCookie();
          redirectToCliCallback(
            pendingCliAuth.callbackUrl,
            pendingCliAuth.token,
            pendingCliAuth.cliState,
          );
        }}
        secondaryLabel={t(($) => $.cli.cancel)}
        onSecondaryAction={() => {
          router.push(paths.login());
        }}
      />
    );
  }

  if (desktopHandoff) {
    return (
      <div className="flex min-h-screen items-center justify-center">
        <Card className="w-full max-w-sm">
          <CardHeader className="text-center">
            <CardTitle className="text-display-sm">
              {t(($) => $.web.desktop_handoff.opening_title)}
            </CardTitle>
            <CardDescription>
              {t(($) => $.web.desktop_handoff.opening_description)}
            </CardDescription>
          </CardHeader>
          <CardContent className="flex justify-center">
            <Button
              variant="outline"
              onClick={() => {
                window.location.href = buildDesktopCallbackUrl(
                  desktopHandoff.token,
                  desktopHandoff.nonce,
                );
              }}
            >
              {t(($) => $.web.desktop_handoff.open_button)}
            </Button>
          </CardContent>
        </Card>
      </div>
    );
  }

  if (error?.kind === "invalid_cli_callback") return <CliCallbackError />;

  if (error) {
    return (
      <div className="flex min-h-screen items-center justify-center">
        <Card className="w-full max-w-sm">
          <CardHeader className="text-center">
            <CardTitle className="text-display-sm">
              {t(($) => $.web.callback.failed_title)}
            </CardTitle>
            <CardDescription>{errorDescription}</CardDescription>
          </CardHeader>
          <CardContent className="flex justify-center">
            <a
              href={paths.login()}
              className="text-primary underline-offset-4 hover:underline"
            >
              {t(($) => $.web.callback.back_to_login)}
            </a>
          </CardContent>
        </Card>
      </div>
    );
  }

  return (
    <div className="flex min-h-screen items-center justify-center">
      <Card className="w-full max-w-sm">
        <CardHeader className="text-center">
          <CardTitle className="text-display-sm">
            {t(($) => $.web.callback.signing_in)}
          </CardTitle>
        </CardHeader>
        <CardContent className="flex justify-center">
          <Loader2 className="h-6 w-6 animate-spin motion-reduce:animate-none text-muted-foreground" />
        </CardContent>
      </Card>
    </div>
  );
}