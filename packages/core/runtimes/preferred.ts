/** The built-in srdcloud runtime identity's provider slug (see
 *  core/runtimes/display.ts and the daemon's codefree-o provider). */
export const CODEFREEO_PROVIDER = "codefreeo";

/**
 * Pick the runtime a fresh agent draft should default to.
 *
 * `preferCodefreeO` is true only when the signed-in user has an ACTIVE
 * srdcloud binding (central refresher status). On such deployments the
 * codefree-o runtime is the intended default — it is the one the srdcloud
 * integration provisions — but the preference must never override an explicit
 * choice, and it degrades to the plain list order when no codefree-o runtime
 * is online/usable, or the binding is absent or expired.
 */
export function pickDefaultRuntime<T extends { provider: string }>(
  usableRuntimes: readonly T[],
  preferCodefreeO: boolean,
): T | undefined {
  if (preferCodefreeO) {
    const codefree = usableRuntimes.find(
      (runtime) => runtime.provider === CODEFREEO_PROVIDER,
    );
    if (codefree) return codefree;
  }
  return usableRuntimes[0];
}