import { queryOptions, useQuery } from "@tanstack/react-query";
import { api } from "../api";
import type { RdcloudStatus } from "../api/client";
import { useConfigStore } from "../config";

export type { RdcloudStatus };

export const rdcloudKeys = {
  all: ["rdcloud"] as const,
  status: () => [...rdcloudKeys.all, "status"] as const,
};

/**
 * The signed-in user's srdcloud token lifecycle, polled cheaply. The server's
 * central refresher owns all mutations; this query only reads. The 5-minute
 * interval matches the server sweep cadence, so an expired lineage surfaces
 * within one sweep even if the inbox notice was missed.
 */
export function rdcloudStatusOptions(enabled: boolean) {
  return queryOptions({
    queryKey: rdcloudKeys.status(),
    queryFn: () => api.rdcloudStatus(),
    enabled,
    staleTime: 60_000,
    refetchInterval: enabled ? 5 * 60_000 : false,
    refetchOnWindowFocus: true,
  });
}

/** Whether this deployment wired srdcloud SSO at all (public config half).
 *  Deployments without it never poll the status endpoint. */
export function useRdcloudConfigured(): boolean {
  return useConfigStore((s) => s.rdcloudClientId !== "" && s.rdcloudAuthUrl !== "");
}

/** Status query gated on the deployment having srdcloud SSO configured.
 *  Callers behind the dashboard guard are already authenticated. */
export function useRdcloudStatus() {
  const configured = useRdcloudConfigured();
  return useQuery(rdcloudStatusOptions(configured));
}