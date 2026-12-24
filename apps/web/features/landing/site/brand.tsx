"use client";

import { cn } from "@multica/ui/lib/utils";
import { toLandingDictionaryLocale, useLocale } from "../i18n";

const BRAND_NAME = {
  zh: "研发云 Agent 工作台",
  en: "Agent Workspace",
  ko: "에이전트 워크스페이스",
  ja: "エージェントワークスペース",
} as const;

/** Neutral self-hosted brand mark: a small stack of nodes, no vendor wordmark. */
export function BrandMark({ className }: { className?: string }) {
  return (
    <svg
      viewBox="0 0 24 24"
      fill="none"
      aria-hidden
      className={cn("size-6", className)}
    >
      <rect x="2.5" y="2.5" width="19" height="19" rx="4" stroke="currentColor" strokeWidth="1.6" />
      <rect x="6.5" y="6.5" width="5" height="5" rx="1" fill="currentColor" />
      <rect x="12.5" y="6.5" width="5" height="5" rx="1" stroke="currentColor" strokeWidth="1.4" />
      <rect x="6.5" y="12.5" width="5" height="5" rx="1" stroke="currentColor" strokeWidth="1.4" />
      <rect x="12.5" y="12.5" width="5" height="5" rx="1" fill="currentColor" />
    </svg>
  );
}

export function BrandWordmark({
  className,
  showName = true,
}: {
  className?: string;
  showName?: boolean;
}) {
  const { locale } = useLocale();
  const name = BRAND_NAME[toLandingDictionaryLocale(locale)];
  return (
    <span className={cn("inline-flex items-center gap-2.5 text-site-ink", className)}>
      <BrandMark className="size-6 shrink-0" />
      {showName ? (
        <span className="text-[0.95rem] font-semibold tracking-tight whitespace-nowrap">
          {name}
        </span>
      ) : null}
    </span>
  );
}
