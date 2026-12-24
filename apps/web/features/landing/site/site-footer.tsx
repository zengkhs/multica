"use client";

import Link from "@/features/landing/components/landing-link";
import { Globe } from "@multica/ui/icons";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@multica/ui/components/ui/select";
import { cn } from "@multica/ui/lib/utils";
import { docsHrefForLocale, localeLabels, locales, useLocale, type Locale } from "../i18n";
import { BrandWordmark } from "./brand";
import { Container, SiteTextLink, focusRing } from "./primitives";

const LANGUAGE_ITEMS: { value: Locale; label: string }[] = locales.map((value) => ({ value, label: localeLabels[value] }));

export function SiteFooter() {
  const { locale, setLocale, t } = useLocale();
  const labels = t.site.footer;
  const docsHref = docsHrefForLocale(locale);

  const groups = [
    {
      title: t.site.nav.resources,
      links: [
        { label: t.site.nav.documentation, href: docsHref, external: true },
        { label: t.site.nav.download, href: "/download" },
        { label: t.site.nav.changelog, href: "/changelog" },
      ],
    },
  ];

  return (
    <footer className="border-t border-site-rule bg-site-canvas text-site-ink">
      <Container className="grid gap-site-block pt-site-section lg:grid-cols-[minmax(0,1fr)_auto] lg:justify-between lg:gap-16">
        <div>
          <Link href="/" aria-label={t.site.header.home} className={cn("inline-flex items-center rounded-sm", focusRing)}>
            <BrandWordmark />
          </Link>
          <p className="mt-4 max-w-[20rem] text-site-small text-site-muted">
            {labels.tagline}
          </p>
          <Select
            items={LANGUAGE_ITEMS}
            value={locale}
            onValueChange={(value) => {
              if (value) setLocale(value);
            }}
          >
            <SelectTrigger
              aria-label={labels.language}
              className={cn(
                "mt-6 h-site-control-sm gap-2 rounded-site-control border-site-line pr-2 pl-2.5 text-site-small text-site-muted transition-colors hover:border-site-line-strong hover:text-site-ink data-popup-open:text-site-ink",
                focusRing,
              )}
            >
              <Globe aria-hidden className="size-4" />
              <SelectValue />
            </SelectTrigger>
            <SelectContent className="landing-light min-w-40" alignItemWithTrigger={false} side="top" align="start">
              {LANGUAGE_ITEMS.map((item) => (
                <SelectItem key={item.value} value={item.value}>
                  {item.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <p className="mt-4 text-site-small text-site-muted">
            {labels.copyright.replace("{year}", String(new Date().getFullYear()))}
          </p>
        </div>

        <nav
          aria-label={labels.navigation}
          className="flex flex-col"
        >
          {groups.map((group) => (
            <div key={group.title}>
              <p className="text-site-small text-site-ink">{group.title}</p>
              <ul className="mt-2 flex flex-col gap-1">
                {group.links.map((link) => (
                  <li key={link.label}>
                    <SiteTextLink
                      href={link.href}
                      external={link.external}
                      className="py-0.5 text-site-small text-site-muted hover:text-site-ink"
                    >
                      {link.label}
                    </SiteTextLink>
                  </li>
                ))}
              </ul>
            </div>
          ))}
        </nav>
      </Container>
    </footer>
  );
}
