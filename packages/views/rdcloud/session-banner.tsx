"use client";

import { useQuery } from "@tanstack/react-query";
import { TriangleAlert } from "@multica/ui/icons";
import { useConfigStore } from "@multica/core/config";
import { rdcloudStatusOptions, useRdcloudConfigured } from "@multica/core/rdcloud";
import { Button } from "@multica/ui/components/ui/button";
import { startRdcloudLogin } from "../auth/rdcloud-login";
import { useT } from "../i18n";
import { useNavigation, currentPath } from "../navigation";

/**
 * The srdcloud expired-session banner, mounted at the top of the dashboard
 * content column (next to the trial notices) so it pushes the page down
 * instead of covering it.
 *
 * Shows only when the server's central refresher reports the user's token
 * lineage as `expired` — a rejected refresh that no retry can repair. The
 * Multica session itself stays valid: the action re-runs the srdcloud
 * authorize flow with `next` bound to the current page, and the existing
 * callback returns the user exactly here. Deliberately NOT dismissible: the
 * state persists until re-login, and hiding it would silently leave
 * codefree-o and project-management access broken.
 */
export function RdcloudSessionBanner() {
  const configured = useRdcloudConfigured();
  const { data } = useQuery(rdcloudStatusOptions(configured));
  const { t } = useT("auth");
  const navigation = useNavigation();
  const clientId = useConfigStore((s) => s.rdcloudClientId);
  const authUrl = useConfigStore((s) => s.rdcloudAuthUrl);
  const redirectUri = useConfigStore((s) => s.rdcloudRedirectUri);

  if (!configured || !data?.bound || data.status !== "expired") return null;

  const relogin = () => {
    void startRdcloudLogin(
      { clientId, authUrl, redirectUri },
      { next: currentPath(navigation) },
    );
  };

  return (
    <section
      role="alert"
      data-slot="rdcloud-session-expired"
      className="mx-3 mt-3 flex shrink-0 flex-wrap items-center gap-x-3 gap-y-2 rounded-lg bg-warning/10 px-4 py-2.5 ring-1 ring-warning/30"
    >
      <TriangleAlert aria-hidden="true" className="size-4 shrink-0 text-warning" />
      <p className="min-w-0 flex-1 text-body">
        <span className="font-semibold">{t(($) => $.rdcloud.session_expired_title)}</span>{" "}
        <span className="text-muted-foreground">{t(($) => $.rdcloud.session_expired_body)}</span>
      </p>
      <Button size="sm" onClick={relogin}>
        {t(($) => $.rdcloud.relogin)}
      </Button>
    </section>
  );
}