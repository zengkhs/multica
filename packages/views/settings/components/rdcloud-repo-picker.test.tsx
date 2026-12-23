import { beforeEach, describe, expect, it, vi } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { renderWithI18n } from "../../test/i18n";

const mockListProjects = vi.hoisted(() => vi.fn());
const mockListRepositories = vi.hoisted(() => vi.fn());
const mockUpdateWorkspace = vi.hoisted(() => vi.fn());
const mockSetQueryData = vi.hoisted(() => vi.fn());

const workspaceRef = vi.hoisted(() => ({
  current: {
    id: "ws-1",
    name: "Acme",
    slug: "acme",
    repos: [] as { url: string; description?: string }[],
  },
}));

vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));
vi.mock("@multica/core/paths", () => ({ useCurrentWorkspace: () => workspaceRef.current }));
vi.mock("@multica/core/workspace/queries", () => ({
  workspaceKeys: { list: () => ["workspaces"] },
}));
vi.mock("@tanstack/react-query", () => ({
  useQueryClient: () => ({ setQueryData: mockSetQueryData }),
}));
vi.mock("@multica/core/api", () => ({
  api: {
    listRdcloudProjects: mockListProjects,
    listRdcloudRepositories: mockListRepositories,
    updateWorkspace: mockUpdateWorkspace,
  },
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

import { RdcloudRepoPicker } from "./rdcloud-repo-picker";

const EXISTING_URL = "https://code.srdcloud.cn/zzzhhw/iotc.git";

beforeEach(() => {
  vi.clearAllMocks();
  workspaceRef.current = {
    id: "ws-1",
    name: "Acme",
    slug: "acme",
    repos: [{ url: EXISTING_URL }],
  };
  mockListProjects.mockResolvedValue({
    projects: [{ id: "105799", name: "zzzhhw", display_name: "株洲智慧环卫" }],
    total: 1,
    page: 1,
  });
  mockListRepositories.mockResolvedValue({
    repositories: [
      {
        id: 477819,
        full_name: "zzzhhw/iotc",
        name: "iotc",
        display_name: "iotc",
        description: "株洲智慧环卫",
        project_id: 105799,
        project_name: "株洲智慧环卫",
        clone_url: EXISTING_URL,
      },
      {
        id: 477820,
        full_name: "zzzhhw/oms-hw",
        name: "oms-hw",
        display_name: "oms-hw",
        description: "订单系统",
        project_id: 105799,
        project_name: "株洲智慧环卫",
        clone_url: "https://code.srdcloud.cn/zzzhhw/oms-hw.git",
      },
    ],
    total: 2,
    page: 1,
    page_count: 1,
  });
  mockUpdateWorkspace.mockImplementation(async (_id: string, payload: object) => ({
    ...workspaceRef.current,
    ...payload,
  }));
});

describe("RdcloudRepoPicker", () => {
  it("lists project repositories and adds the selected clone URLs to the workspace", async () => {
    const onOpenChange = vi.fn();
    const user = userEvent.setup();
    renderWithI18n(
      <RdcloudRepoPicker connectionId="conn-1" open onOpenChange={onOpenChange} />,
    );

    expect(await screen.findByText("zzzhhw/oms-hw")).toBeInTheDocument();
    expect(mockListProjects).toHaveBeenCalledWith("ws-1", "conn-1");
    expect(mockListRepositories).toHaveBeenCalledWith("ws-1", "conn-1", {
      project_id: "105799",
      search: "",
      page: 1,
      page_size: 50,
    });

    // A repository already in the workspace is checked and cannot be toggled.
    expect(screen.getByRole("checkbox", { name: /zzzhhw\/iotc/ })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: /zzzhhw\/iotc/ })).toHaveAttribute(
      "aria-disabled",
      "true",
    );

    await user.click(screen.getByRole("checkbox", { name: /zzzhhw\/oms-hw/ }));
    await user.click(screen.getByRole("button", { name: "Add selected" }));

    await waitFor(() =>
      expect(mockUpdateWorkspace).toHaveBeenCalledWith("ws-1", {
        repos: [
          { url: EXISTING_URL },
          { url: "https://code.srdcloud.cn/zzzhhw/oms-hw.git", description: "订单系统" },
        ],
      }),
    );
    expect(onOpenChange).toHaveBeenCalledWith(false);
  });

  it("switches the project from the select and reloads its repositories", async () => {
    mockListProjects.mockResolvedValue({
      projects: [
        { id: "105799", name: "zzzhhw", display_name: "株洲智慧环卫" },
        { id: "200001", name: "zj", display_name: "住建-泛行业应用" },
      ],
      total: 2,
      page: 1,
    });
    const user = userEvent.setup();
    renderWithI18n(
      <RdcloudRepoPicker connectionId="conn-1" open onOpenChange={vi.fn()} />,
    );
    await screen.findByText("zzzhhw/oms-hw");

    await user.click(document.getElementById("rdcloud-project")!);
    await user.click(await screen.findByRole("option", { name: "住建-泛行业应用" }));

    await waitFor(() =>
      expect(mockListRepositories).toHaveBeenLastCalledWith("ws-1", "conn-1", {
        project_id: "200001",
        search: "",
        page: 1,
        page_size: 50,
      }),
    );
  });

  it("searches within the selected project", async () => {
    const user = userEvent.setup();
    renderWithI18n(
      <RdcloudRepoPicker connectionId="conn-1" open onOpenChange={vi.fn()} />,
    );
    await screen.findByText("zzzhhw/oms-hw");

    await user.type(screen.getByLabelText("Search repositories"), "oms");
    await waitFor(() =>
      expect(mockListRepositories).toHaveBeenLastCalledWith("ws-1", "conn-1", {
        project_id: "105799",
        search: "oms",
        page: 1,
        page_size: 50,
      }),
    );
  });
});
