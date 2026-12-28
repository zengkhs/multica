import {
  matchLocale,
  SUPPORTED_LOCALES,
  type SupportedLocale,
} from "@multica/core/i18n";

export const MULTICA_LOCALE_HEADER = "x-multica-locale";

// Self-hosted rdcloud deployment: first-time visitors (no `multica-locale`
// cookie) see Simplified Chinese. Once a visitor explicitly chooses a language,
// the cookie takes precedence over this default and over Accept-Language.
export const DEFAULT_WEB_LOCALE: SupportedLocale = "zh-Hans";

export function isSupportedLocale(
  value: string | null,
): value is SupportedLocale {
  return (
    value !== null &&
    (SUPPORTED_LOCALES as readonly string[]).includes(value)
  );
}

export function resolveLocaleFromSignals({
  cookieLocale,
}: {
  cookieLocale?: string | null;
  acceptLanguage?: string | null;
}): SupportedLocale {
  // Self-hosted default: an explicit language choice always wins; without one
  // we default to Chinese rather than guessing from browser Accept-Language.
  if (cookieLocale) {
    const matched = matchLocale([cookieLocale]);
    // `matchLocale` falls back to upstream "en" for unrecognized values; treat
    // those as no choice unless the cookie itself asked for English.
    if (
      matched !== "en" ||
      cookieLocale.toLowerCase() === "en" ||
      cookieLocale.toLowerCase().startsWith("en-")
    ) {
      return matched;
    }
  }
  return DEFAULT_WEB_LOCALE;
}
