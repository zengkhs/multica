import { describe, expect, it } from "vitest";
import {
  DEFAULT_WEB_LOCALE,
  isSupportedLocale,
  resolveLocaleFromSignals,
} from "./locale-routing";

describe("locale routing", () => {
  it("accepts only app-supported locale identifiers", () => {
    expect(isSupportedLocale("en")).toBe(true);
    expect(isSupportedLocale("zh-Hans")).toBe(true);
    expect(isSupportedLocale("ko")).toBe(true);
    expect(isSupportedLocale("ja")).toBe(true);
    expect(isSupportedLocale("zh")).toBe(false);
    expect(isSupportedLocale(null)).toBe(false);
  });

  it("defaults to Simplified Chinese when no language cookie is set", () => {
    expect(DEFAULT_WEB_LOCALE).toBe("zh-Hans");
    expect(resolveLocaleFromSignals({})).toBe("zh-Hans");
    expect(
      resolveLocaleFromSignals({ acceptLanguage: "en-US,en;q=0.9" }),
    ).toBe("zh-Hans");
    expect(
      resolveLocaleFromSignals({ acceptLanguage: "zh-CN,zh;q=0.9,en;q=0.8" }),
    ).toBe("zh-Hans");
  });

  it("normalizes legacy landing zh cookies to the app locale", () => {
    expect(
      resolveLocaleFromSignals({
        cookieLocale: "zh",
        acceptLanguage: "en-US,en;q=0.9",
      }),
    ).toBe("zh-Hans");
  });

  it("prefers cookie locale over browser language", () => {
    expect(
      resolveLocaleFromSignals({
        cookieLocale: "en",
        acceptLanguage: "zh-CN,zh;q=0.9",
      }),
    ).toBe("en");
  });

  it("matches regional cookie locales", () => {
    expect(resolveLocaleFromSignals({ cookieLocale: "ko-KR" })).toBe("ko");
    expect(resolveLocaleFromSignals({ cookieLocale: "ja-JP" })).toBe("ja");
  });

  it("falls back to the default for unrecognized cookies", () => {
    expect(resolveLocaleFromSignals({ cookieLocale: "x-private-only" })).toBe(
      "zh-Hans",
    );
  });
});
