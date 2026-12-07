// @vitest-environment jsdom

import { cleanup, fireEvent, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { RdcloudStatus } from "@multica/core/rdcloud";
import { renderWithI18n } from "../test/i18n";
import { RdcloudSessionBanner } from "./session-banner";

const h = vi.hoisted(() => ({
  configured: true,
  status: undefined as RdcloudStatus | undefined,
  nav: {
    pathname: "/acme/issues",
    searchParams: new URLSearchParams(),
    hash: "",
  },
  startLogin: vi.fn(),
}));

vi.mock("@multica/core/rdcloud", () => ({
  useRdcloudConfigured: () => h.configured,
  rdcloudStatusOptions: (enabled: boolean) => ({
    queryKey: ["rdcloud", "status"],
    enabled,
  }),
}));
vi.mock("@tanstack/react-query", async () => {
  const actual = await vi.importActual<typeof import("@tanstack/react-query")>("@tanstack/react-query");
  return { ...actual, useQuery: () => ({ data: h.status }) };
});
vi.mock("@multica/core/config", () => ({
  useConfigStore: (selector: (state: Record<string, string>) => unknown) =>
    selector({
      rdcloudClientId: "multica-web",
      rdcloudAuthUrl: "https://srdcloud.example.com/login/oauth/authorize",
      rdcloudRedirectUri: "https://multica.example.com/auth/callback",
    }),
}));
vi.mock("../navigation", async () => {
  const actual = await vi.importActual<typeof import("../navigation")>("../navigation");
  return { ...actual, useNavigation: () => h.nav };
});
vi.mock("../auth/rdcloud-login", () => ({ startRdcloudLogin: h.startLogin }));

beforeEach(() => {
  h.configured = true;
  h.status = undefined;
  h.nav = { pathname: "/acme/issues", searchParams: new URLSearchParams(), hash: "" };
  h.startLogin.mockReset();
  h.startLogin.mockResolvedValue(true);
});
afterEach(cleanup);

describe("RdcloudSessionBanner", () => {
  it("stays silent unless the server reports an expired lineage", () => {
    const cases: Array<[boolean, RdcloudStatus | undefined]> = [
      [false, { bound: true, status: "expired" }], // deployment without srdcloud
      [true, undefined], // status not answered yet
      [true, { bound: false }], // never signed in through srdcloud
      [true, { bound: true, status: "active" }], // healthy lineage
    ];
    for (const [configured, status] of cases) {
      h.configured = configured;
      h.status = status;
      const { unmount } = renderWithI18n(<RdcloudSessionBanner />);
      expect(screen.queryByRole("alert")).not.toBeInTheDocument();
      unmount();
    }
  });

  it("shows a non-dismissible alert with the re-login action when expired", () => {
    h.status = { bound: true, status: "expired" };
    renderWithI18n(<RdcloudSessionBanner />);

    const alert = screen.getByRole("alert");
    expect(alert).toHaveTextContent("srdcloud sign-in expired");
    expect(alert).toHaveTextContent("Multica can no longer refresh your srdcloud token.");
    // Exactly one button: re-login. Hiding the banner would silently leave
    // codefree-o and project-management access broken.
    const buttons = screen.getAllByRole("button");
    expect(buttons).toHaveLength(1);
    expect(buttons[0]).toHaveTextContent("Sign in with srdcloud");
  });

  it("re-runs the authorize flow with next bound to the exact current page", () => {
    h.status = { bound: true, status: "expired" };
    h.nav = {
      pathname: "/acme/issues",
      searchParams: new URLSearchParams("tab=open"),
      hash: "#top",
    };
    renderWithI18n(<RdcloudSessionBanner />);

    fireEvent.click(screen.getByRole("button", { name: "Sign in with srdcloud" }));
    expect(h.startLogin).toHaveBeenCalledTimes(1);
    expect(h.startLogin).toHaveBeenCalledWith(
      {
        clientId: "multica-web",
        authUrl: "https://srdcloud.example.com/login/oauth/authorize",
        redirectUri: "https://multica.example.com/auth/callback",
      },
      { next: "/acme/issues?tab=open#top" },
    );
  });
});