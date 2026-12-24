"use client";

import { Suspense, useCallback, useEffect, useState } from "react";
import { useSearchParams, useRouter } from "next/navigation";
import { useQueryClient } from "@tanstack/react-query";
import { useAuthStore, sanitizeNextUrl } from "@multica/core/auth";
import { api } from "@multica/core/api";
import { workspaceKeys } from "@multica/core/workspace/queries";
import { paths, resolvePostAuthDestination } from "@multica/core/paths";
import {
  Card,
  CardHeader,
  CardTitle,
  CardDescription,
  CardContent,
} from "@multica/ui/components/ui/card";
import { Button } from "@multica/ui/components/ui/button";
import { Input } from "@multica/ui/components/ui/input";
import { Loader2 } from "@multica/ui/icons";
import { useT } from "@multica/views/i18n";
import { pollRdcloudManualCode } from "@multica/views/auth";

// The shared poller's timeout message is internal English; the page maps it
// to translated copy instead of leaking the raw string to the user.
const MANUAL_POLL_TIMEOUT = "timed out waiting for authorization code";

function RdcloudQR() {
  const { t } = useT("auth");
  const searchParams = useSearchParams();
  const router = useRouter();
  const qc = useQueryClient();
  const loginWithRdcloud = useAuthStore((s) => s.loginWithRdcloud);
  const loginId = searchParams.get("login_id") ?? "";
  const authorizeUrl = searchParams.get("authorize_url") ?? "";
  // Optional post-login destination (e.g. the expired-session banner sends
  // the page the user was on); sanitized the same way as the OAuth callback.
  const nextUrl = sanitizeNextUrl(searchParams.get("next"));
  const [code, setCode] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [polling, setPolling] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // Exchange the submitted code for a JWT and land on the same post-auth
  // destination the normal web callback uses (workspaces list cache +
  // resolver), so a manual sign-in never falls through to the marketing
  // landing page.
  const completeLogin = useCallback(
    async (authCode: string, verifier: string, redirectUri: string) => {
      try {
        const user = await loginWithRdcloud(
          authCode,
          redirectUri,
          verifier || undefined,
        );
        const wsList = await api.listWorkspaces();
        qc.setQueryData(workspaceKeys.list(), wsList);
        router.push(
          nextUrl ??
            resolvePostAuthDestination(wsList, user.onboarded_at != null),
        );
      } catch (err) {
        setError(
          err instanceof Error && err.message
            ? err.message
            : t(($) => $.web.callback.login_failed),
        );
      }
    },
    [loginWithRdcloud, router, qc, t, nextUrl],
  );

  // A session created earlier may already hold a submitted code (e.g. the
  // user pasted it in another tab); complete immediately if so.
  useEffect(() => {
    if (!loginId || !authorizeUrl) return;
    api
      .rdcloudManualPoll(loginId)
      .then((resp) => {
        if (resp.code) {
          void completeLogin(
            resp.code,
            resp.codeVerifier ?? "",
            resp.redirectUri ?? "",
          );
        }
      })
      .catch(() => {
        // Session not ready yet — the user submits the code manually below.
      });
  }, [loginId, authorizeUrl, completeLogin]);

  async function handleSubmit(e: React.FormEvent) {
    e.preventDefault();
    if (!code.trim() || !loginId) return;
    setSubmitting(true);
    setError(null);
    try {
      await api.rdcloudManualSubmit(loginId, code.trim());
      setCode("");
      setPolling(true);
      const { code: authCode, codeVerifier, redirectUri } =
        await pollRdcloudManualCode(loginId);
      setPolling(false);
      await completeLogin(authCode, codeVerifier, redirectUri);
      setSubmitting(false);
    } catch (err) {
      setPolling(false);
      setSubmitting(false);
      setError(
        err instanceof Error && err.message === MANUAL_POLL_TIMEOUT
          ? t(($) => $.rdcloud.manual.timeout)
          : err instanceof Error && err.message
            ? err.message
            : t(($) => $.web.callback.login_failed),
      );
    }
  }

  if (!loginId || !authorizeUrl) {
    return (
      <div className="flex min-h-screen items-center justify-center">
        <Card className="w-full max-w-sm">
          <CardHeader className="text-center">
            <CardTitle className="text-display-sm">
              {t(($) => $.rdcloud.manual.invalid_session)}
            </CardTitle>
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
    <div className="flex min-h-screen items-center justify-center bg-background px-4">
      <Card className="w-full max-w-md">
        <CardHeader className="text-center">
          <CardTitle className="text-display-sm">
            {t(($) => $.rdcloud.manual.title)}
          </CardTitle>
          <CardDescription>
            {t(($) => $.rdcloud.manual.description)}
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          {/* Authorize URL display */}
          <div className="rounded-lg border bg-muted/50 p-3 space-y-2">
            <p className="text-xs text-muted-foreground">
              {t(($) => $.rdcloud.manual.authorize_label)}
            </p>
            <a
              href={authorizeUrl}
              target="_blank"
              rel="noreferrer"
              className="inline-block text-sm text-primary underline underline-offset-4"
            >
              {t(($) => $.rdcloud.manual.open_authorize)}
            </a>
            <p className="break-all text-xs font-mono">{authorizeUrl}</p>
          </div>

          {/* Code input */}
          <form onSubmit={handleSubmit} className="space-y-3">
            <div className="space-y-1.5">
              <label className="text-sm font-medium">
                {t(($) => $.rdcloud.manual.code_label)}
              </label>
              <Input
                type="text"
                value={code}
                onChange={(e) => setCode(e.target.value)}
                placeholder={t(($) => $.rdcloud.manual.code_placeholder)}
                disabled={submitting || polling}
                autoComplete="off"
              />
            </div>
            <Button
              type="submit"
              className="w-full"
              disabled={submitting || polling || !code.trim()}
            >
              {submitting
                ? t(($) => $.rdcloud.manual.submitting)
                : t(($) => $.rdcloud.manual.submit)}
            </Button>
          </form>

          {/* Status */}
          {polling && (
            <div className="flex items-center gap-2 text-sm text-muted-foreground">
              <Loader2 className="h-4 w-4 animate-spin" />
              {t(($) => $.rdcloud.manual.signing_in)}
            </div>
          )}
          {error && (
            <div className="rounded-lg border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive">
              {error}
            </div>
          )}
        </CardContent>
      </Card>
    </div>
  );
}

export default function RdcloudQRPage() {
  return (
    <Suspense fallback={null}>
      <RdcloudQR />
    </Suspense>
  );
}
