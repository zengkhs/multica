import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { I18nProvider } from "@multica/core/i18n/react";
import { configStore } from "@multica/core/config";
import { paths } from "@multica/core/paths";
import { RESOURCES } from "@multica/views/locales";
import { ApiError } from "@multica/core/api";
import {
  createGoogleOAuthState,
  type GoogleOAuthStateMetadata,
} from "@multica/views/auth";

const {
  mockPush,
  mockRouter,
  mockSearchParams,
  mockLoginWithRdcloud,
  mockLoginWithGoogle,
  mockListWorkspaces,
  mockListMyInvitations,
  mockSetQueryData,
  mockQueryClient,
} = vi.hoisted(() => {
  const mockPush = vi.fn();
  const mockSetQueryData = vi.fn();
  return {
    mockPush,
    mockRouter: { push: mockPush },
    mockSearchParams: new URLSearchParams(),
    mockLoginWithRdcloud: vi.fn(),
    mockLoginWithGoogle: vi.fn(),
    mockListWorkspaces: vi.fn(),
    mockListMyInvitations: vi.fn(),
    mockSetQueryData,
    mockQueryClient: { setQueryData: mockSetQueryData },
  };
});

vi.mock("@multica/core/logger", async () => {
  const actual =
    await vi.importActual<typeof import("@multica/core/logger")>(
      "@multica/core/logger",
    );
  return {
    ...actual,
    createLogger: () => ({
      debug: vi.fn(),
      info: vi.fn(),
      warn: vi.fn(),
      error: vi.fn(),
    }),
  };
});

const makeUser = (
  overrides: Partial<{ email: string; onboarded_at: string | null }> = {},
) => ({
  id: "user-1",
  name: "Test",
  email: "test@chinatelecom.cn",
  avatar_url: null,
  onboarded_at: null,
  onboarding_questionnaire: {},
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
  ...overrides,
});

vi.mock("next/navigation", () => ({
  useRouter: () => mockRouter,
  useSearchParams: () => mockSearchParams,
}));

vi.mock("@tanstack/react-query", () => ({
  useQueryClient: () => mockQueryClient,
}));

vi.mock("@multica/core/auth", async () => {
  const actual =
    await vi.importActual<typeof import("@multica/core/auth")>(
      "@multica/core/auth",
    );
  return {
    ...actual,
    useAuthStore: (selector: (s: unknown) => unknown) =>
      selector({
        loginWithRdcloud: mockLoginWithRdcloud,
        loginWithGoogle: mockLoginWithGoogle,
      }),
  };
});

vi.mock("@multica/core/workspace/queries", () => ({
  workspaceKeys: {
    list: () => ["workspaces"],
    myInvitations: () => ["invitations", "mine"],
  },
}));

vi.mock("@multica/core/api", async () => {
  const actual = await vi.importActual<typeof import("@multica/core/api")>(
    "@multica/core/api",
  );
  return {
    ...actual,
    api: {
      listWorkspaces: mockListWorkspaces,
      listMyInvitations: mockListMyInvitations,
      rdcloudLogin: vi.fn(),
      googleLogin: vi.fn(),
    },
  };
});

import RdcloudCallbackPage from "./page";

function renderCallback(locale: "en" | "zh-Hans" = "en") {
  return render(
    <I18nProvider locale={locale} resources={RESOURCES}>
      <RdcloudCallbackPage />
    </I18nProvider>,
  );
}

function seedOAuthState(metadata: GoogleOAuthStateMetadata = {}): string {
  const state = createGoogleOAuthState(metadata);
  mockSearchParams.set("state", state);
  return state;
}

describe("RdcloudCallbackPage", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    window.sessionStorage.clear();
    configStore.setState({
      configStatus: "ready",
      allowPrivateCliCallback: false,
      rdcloudRedirectUri: "",
    });
    Array.from(mockSearchParams.keys()).forEach((k) =>
      mockSearchParams.delete(k),
    );
    mockSearchParams.set("code", "test-code");
    seedOAuthState();
    mockLoginWithRdcloud.mockResolvedValue(makeUser());
    mockListWorkspaces.mockResolvedValue([]);
    mockListMyInvitations.mockResolvedValue([]);
  });

  it("rejects a missing state without calling /auth/rdcloud", async () => {
    const { api: mockedApi } = await import("@multica/core/api");
    mockSearchParams.delete("state");

    renderCallback();

    expect(
      await screen.findByText(/session state is missing or expired/i),
    ).toBeInTheDocument();
    expect(mockLoginWithRdcloud).not.toHaveBeenCalled();
    expect(mockedApi.rdcloudLogin).not.toHaveBeenCalled();
    expect(mockPush).not.toHaveBeenCalled();
  });

  it("rejects a forged state without calling /auth/rdcloud", async () => {
    const { api: mockedApi } = await import("@multica/core/api");
    mockSearchParams.set("state", "forged-random-state");

    renderCallback("zh-Hans");

    expect(await screen.findByText(/登录状态校验失败/)).toBeInTheDocument();
    expect(mockLoginWithRdcloud).not.toHaveBeenCalled();
    expect(mockedApi.rdcloudLogin).not.toHaveBeenCalled();
  });

  it("exchanges the code against the srdcloud callback path, not Google's", async () => {
    renderCallback();

    await waitFor(() => {
      expect(mockLoginWithRdcloud).toHaveBeenCalledWith(
        "test-code",
        expect.stringContaining("/auth/rdcloud/callback"),
      );
    });
    expect(mockLoginWithGoogle).not.toHaveBeenCalled();
    const { api: mockedApi } = await import("@multica/core/api");
    expect(mockedApi.googleLogin).not.toHaveBeenCalled();
  });

  it("exchanges against the configured vendor relay redirect_uri", async () => {
    // The authorize leg used the vendor's registered relay URL; the token
    // exchange must repeat it verbatim, not this route's own origin.
    configStore.setState({
      rdcloudRedirectUri:
        "https://srdcloud.example.com/login/oauth-srdcloud-redirect",
    });
    renderCallback();

    await waitFor(() => {
      expect(mockLoginWithRdcloud).toHaveBeenCalledWith(
        "test-code",
        "https://srdcloud.example.com/login/oauth-srdcloud-redirect",
      );
    });
  });

  it("waits for the config before exchanging the code", async () => {
    configStore.setState({ configStatus: "loading" });
    renderCallback();
    // The code must not burn while the relay redirect_uri is still unknown.
    expect(mockLoginWithRdcloud).not.toHaveBeenCalled();

    act(() => {
      configStore.setState({ configStatus: "ready" });
    });
    await waitFor(() => {
      expect(mockLoginWithRdcloud).toHaveBeenCalledWith(
        "test-code",
        expect.stringContaining("/auth/rdcloud/callback"),
      );
    });
  });

  it("replays the PKCE verifier bound to the OAuth state", async () => {
    seedOAuthState({ codeVerifier: "verifier-43-chars" });
    renderCallback();
    await waitFor(() => {
      expect(mockLoginWithRdcloud).toHaveBeenCalledWith(
        "test-code",
        expect.stringContaining("/auth/rdcloud/callback"),
        "verifier-43-chars",
      );
    });
  });

  it("passes the PKCE verifier through the CLI exchange", async () => {
    const { api: mockedApi } = await import("@multica/core/api");
    const mockRdcloudLogin = mockedApi.rdcloudLogin as ReturnType<typeof vi.fn>;
    seedOAuthState({
      cliCallback: "http://127.0.0.1:46233/callback",
      cliState: "abc123",
      codeVerifier: "verifier-43-chars",
    });
    mockRdcloudLogin.mockResolvedValue({
      token: "cli-jwt-token",
      user: makeUser(),
    });
    renderCallback();
    await waitFor(() => {
      expect(mockRdcloudLogin).toHaveBeenCalledWith(
        "test-code",
        expect.stringContaining("/auth/rdcloud/callback"),
        "verifier-43-chars",
      );
    });
  });

  it("routes an un-onboarded user with no invitations to /onboarding", async () => {
    renderCallback();
    await waitFor(() => {
      expect(mockPush).toHaveBeenCalledWith(paths.onboarding());
    });
  });

  it("honors a safe next= target", async () => {
    seedOAuthState({ next: "/invite/abc123" });
    renderCallback();
    await waitFor(() => {
      expect(mockPush).toHaveBeenCalledWith("/invite/abc123");
    });
    expect(mockListMyInvitations).not.toHaveBeenCalled();
  });

  it("localizes the srdcloud missing-email diagnosis", async () => {
    mockLoginWithRdcloud.mockRejectedValue(
      new ApiError("srdcloud did not provide an email address", 400, "Bad Request", {
        code: "rdcloud_account_no_email",
      }),
    );

    renderCallback("zh-Hans");

    expect(
      await screen.findByText("研发云未提供本次登录所需的邮箱地址。"),
    ).toBeInTheDocument();
    expect(mockPush).not.toHaveBeenCalled();
  });

  it("names srdcloud, not Google, in the invalid-code diagnosis", async () => {
    mockLoginWithRdcloud.mockRejectedValue(
      new ApiError("code invalid", 400, "Bad Request", {
        code: "oauth_code_invalid",
      }),
    );

    renderCallback("zh-Hans");

    expect(
      await screen.findByText(
        "研发云授权码无效、已过期或已被使用，请重新登录。",
      ),
    ).toBeInTheDocument();
  });

  it("does not turn a 5xx provider failure into a user diagnosis", async () => {
    mockLoginWithRdcloud.mockRejectedValue(
      new ApiError("internal provider detail", 502, "Bad Gateway", {
        code: "oauth_code_invalid",
      }),
    );

    renderCallback("zh-Hans");

    expect(await screen.findByText("无法完成登录，请重试。")).toBeInTheDocument();
    expect(
      screen.queryByText("internal provider detail"),
    ).not.toBeInTheDocument();
  });

  it("shows CLI confirmation with the target host and only redirects on click", async () => {
    const { api: mockedApi } = await import("@multica/core/api");
    const mockRdcloudLogin = mockedApi.rdcloudLogin as ReturnType<typeof vi.fn>;

    const hrefSetter = vi.fn();
    const originalLocation = window.location;
    Object.defineProperty(window, "location", {
      configurable: true,
      writable: true,
      value: {
        ...originalLocation,
        set href(value: string) {
          hrefSetter(value);
        },
      },
    });

    try {
      seedOAuthState({
        cliCallback: "http://127.0.0.1:46233/callback",
        cliState: "abc123",
      });
      mockRdcloudLogin.mockResolvedValue({
        token: "cli-jwt-token",
        user: makeUser({ email: "cli-user@chinatelecom.cn" }),
      });

      renderCallback();

      await waitFor(() => {
        expect(mockRdcloudLogin).toHaveBeenCalledWith(
          "test-code",
          expect.stringContaining("/auth/rdcloud/callback"),
        );
      });

      expect(await screen.findByText("Authorize CLI")).toBeInTheDocument();
      expect(screen.getByTestId("cli-callback-host")).toHaveTextContent(
        "127.0.0.1:46233",
      );
      // Must NOT auto-redirect before user confirmation.
      expect(hrefSetter).not.toHaveBeenCalled();
      expect(mockLoginWithRdcloud).not.toHaveBeenCalled();

      fireEvent.click(screen.getByRole("button", { name: "Authorize" }));

      expect(hrefSetter).toHaveBeenCalledWith(
        "http://127.0.0.1:46233/callback?token=cli-jwt-token&state=abc123",
      );
    } finally {
      Object.defineProperty(window, "location", {
        configurable: true,
        value: originalLocation,
      });
    }
  });

  it("blocks an invalid CLI callback stored in OAuth state", async () => {
    const { api: mockedApi } = await import("@multica/core/api");
    seedOAuthState({
      cliCallback: "https://evil.com/callback",
      cliState: "abc",
    });

    renderCallback();

    expect(
      await screen.findByText("CLI authorization incomplete"),
    ).toBeInTheDocument();
    expect(mockedApi.rdcloudLogin).not.toHaveBeenCalled();
    expect(mockPush).not.toHaveBeenCalled();
  });

  it("hands off to Desktop with the nonce via deep link", async () => {
    const { api: mockedApi } = await import("@multica/core/api");
    const mockRdcloudLogin = mockedApi.rdcloudLogin as ReturnType<typeof vi.fn>;
    const hrefSetter = vi.fn();
    const originalLocation = window.location;
    Object.defineProperty(window, "location", {
      configurable: true,
      writable: true,
      value: {
        ...originalLocation,
        set href(value: string) {
          hrefSetter(value);
        },
      },
    });

    try {
      seedOAuthState({
        platform: "desktop",
        desktopNonce: "desktop-nonce-999",
      });
      mockRdcloudLogin.mockResolvedValue({
        token: "desktop-jwt",
        user: makeUser(),
      });

      renderCallback();

      await waitFor(() => {
        expect(hrefSetter).toHaveBeenCalledWith(
          "multica://auth/callback?token=desktop-jwt&nonce=desktop-nonce-999",
        );
      });
    } finally {
      Object.defineProperty(window, "location", {
        configurable: true,
        value: originalLocation,
      });
    }
  });
});