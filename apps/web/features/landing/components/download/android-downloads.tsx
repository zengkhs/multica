"use client";

import { cn } from "@multica/ui/lib/utils";
import { useLocale } from "../../i18n";
import { Container, Eyebrow, SiteTextLink, actionClassName, focusRing } from "../../site/primitives";
import { SELF_HOSTED_DOWNLOAD_DIR_URL, type MobileRelease } from "../../utils/download-source";
import { formatSize } from "../../utils/download-target";

const RECOMMENDED_ARCH = "arm64-v8a";

/**
 * Android APK downloads from the self-hosted manifest's `mobile` section.
 * Hidden when the manifest carries no Android build.
 */
export function AndroidDownloads({ mobile }: { mobile?: MobileRelease }) {
  const { t } = useLocale();
  const d = t.download.android;
  if (!mobile || mobile.artifacts.length === 0) return null;

  const artifacts = [...mobile.artifacts].sort((a, b) => {
    if (a.arch === RECOMMENDED_ARCH) return -1;
    if (b.arch === RECOMMENDED_ARCH) return 1;
    return a.arch.localeCompare(b.arch);
  });

  return (
    <section id="android" className="border-t border-site-rule py-site-section">
      <Container className="grid gap-8 lg:grid-cols-[5fr_7fr] lg:items-center lg:gap-16">
        <div>
          <Eyebrow>Android</Eyebrow>
          <h2 className="mt-3 font-site-display text-site-title text-site-ink text-balance">{d.title}</h2>
          <p className="mt-3 max-w-[30rem] text-site-body text-site-muted text-pretty">{d.sub}</p>
        </div>
        <div className="overflow-hidden rounded-site-panel border border-site-line bg-site-surface">
          <div className="flex items-center justify-between gap-4 border-b border-site-line px-4 py-3">
            <span className="text-site-small text-site-ink">
              {mobile.version ? d.version.replace("{version}", mobile.version) : d.title}
            </span>
            <SiteTextLink
              href={SELF_HOSTED_DOWNLOAD_DIR_URL}
              external
              className="text-site-small text-site-muted hover:text-site-ink"
            >
              {d.allReleases}
            </SiteTextLink>
          </div>
          <ul>
            {artifacts.map((artifact) => (
              <li
                key={artifact.arch}
                className="flex flex-wrap items-center gap-x-3 gap-y-2 border-t border-site-rule px-4 py-3 first:border-t-0"
              >
                <span className="flex min-w-fit flex-1 flex-wrap items-center gap-1.5 text-site-small">
                  <span className="font-site-mono text-site-ink">{artifact.arch}</span>
                  {artifact.arch === RECOMMENDED_ARCH ? (
                    <span className="rounded-site-inner border border-site-line bg-site-surface px-1.5 py-0.5 text-[0.75rem] text-site-ink-secondary">
                      {d.recommended}
                    </span>
                  ) : null}
                  {artifact.size ? (
                    <span className="text-site-muted">{formatSize(artifact.size)}</span>
                  ) : null}
                </span>
                <a
                  href={artifact.url}
                  download
                  className={cn(
                    actionClassName("secondary"),
                    focusRing,
                    "border-site-line-strong text-site-ink hover:bg-site-hover",
                  )}
                >
                  {d.download}
                </a>
              </li>
            ))}
          </ul>
        </div>
      </Container>
    </section>
  );
}
