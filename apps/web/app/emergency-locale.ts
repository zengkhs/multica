import type { SupportedLocale } from "@multica/core/i18n";
import { createBrowserCookieLocaleAdapter } from "@multica/core/i18n/browser";
import {
  DEFAULT_WEB_LOCALE,
  resolveLocaleFromSignals,
} from "@/lib/locale-routing";

export function resolveEmergencyLocale(): SupportedLocale {
  const adapter = createBrowserCookieLocaleAdapter();
  try {
    return resolveLocaleFromSignals({ cookieLocale: adapter.getUserChoice() });
  } catch {
    // A blocked cookie should not be able to break the last-resort UI.
    return DEFAULT_WEB_LOCALE;
  }
}
