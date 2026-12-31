import { beforeEach, describe, expect, it, vi } from "vitest";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { toast } from "sonner";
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
  localStorage.clear();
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
      page_size: 100,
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
        page_size: 100,
      }),
    );
  });

  it("remembers the last selected project per connection", async () => {
    mockListProjects.mockResolvedValue({
      projects: [
        { id: "105799", name: "zzzhhw", display_name: "株洲智慧环卫" },
        { id: "200001", name: "zj", display_name: "住建-泛行业应用" },
      ],
      total: 2,
      page: 1,
    });
    const user = userEvent.setup();
    const first = renderWithI18n(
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
        page_size: 100,
      }),
    );
    first.unmount();

    mockListRepositories.mockClear();
    renderWithI18n(
      <RdcloudRepoPicker connectionId="conn-1" open onOpenChange={vi.fn()} />,
    );
    await waitFor(() =>
      expect(mockListRepositories).toHaveBeenCalledWith("ws-1", "conn-1", {
        project_id: "200001",
        search: "",
        page: 1,
        page_size: 100,
      }),
    );
  });

  it("falls back to the first project when the remembered one is no longer available", async () => {
    localStorage.setItem("multica:rdcloud_picker_project:ws-1:conn-1", "gone");
    renderWithI18n(
      <RdcloudRepoPicker connectionId="conn-1" open onOpenChange={vi.fn()} />,
    );
    await waitFor(() =>
      expect(mockListRepositories).toHaveBeenCalledWith("ws-1", "conn-1", {
        project_id: "105799",
        search: "",
        page: 1,
        page_size: 100,
      }),
    );
    expect(
      localStorage.getItem("multica:rdcloud_picker_project:ws-1:conn-1"),
    ).toBe("105799");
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
        page_size: 100,
      }),
    );
  });

  it("groups child projects under their parent and supports project search", async () => {
    mockListProjects.mockResolvedValue({
      projects: [
        { id: "44024", name: "zjncsybxmj", display_name: "智慧城市事业部项目集", status: "actived" },
        {
          id: "105799",
          name: "zzzhhw",
          display_name: "株洲智慧环卫",
          parent_project_id: "44024",
          parent_project_display_name: "智慧城市事业部项目集",
          status: "actived",
        },
        { id: "200001", name: "zj", display_name: "住建-泛行业应用", status: "actived" },
      ],
      total: 3,
      page: 1,
    });
    const user = userEvent.setup();
    renderWithI18n(
      <RdcloudRepoPicker connectionId="conn-1" open onOpenChange={vi.fn()} />,
    );
    await screen.findByText("zzzhhw/oms-hw");

    await user.click(document.getElementById("rdcloud-project")!);
    expect(
      await screen.findByRole("option", { name: "└ 株洲智慧环卫" }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole("option", { name: "住建-泛行业应用" }),
    ).toBeInTheDocument();

    await user.type(screen.getByLabelText("Search projects"), "株洲");
    expect(
      screen.queryByRole("option", { name: "住建-泛行业应用" }),
    ).not.toBeInTheDocument();
    expect(
      screen.getByRole("option", { name: "└ 株洲智慧环卫" }),
    ).toBeInTheDocument();
  });

  it("renders a parent with children once as a selectable heading and keeps standalone projects flat", async () => {
    mockListProjects.mockResolvedValue({
      projects: [
        { id: "44024", name: "zjncsybxmj", display_name: "智慧城市事业部项目集", status: "actived" },
        {
          id: "105799",
          name: "zzzhhw",
          display_name: "株洲智慧环卫",
          parent_project_id: "44024",
          parent_project_display_name: "智慧城市事业部项目集",
          status: "actived",
        },
        { id: "200001", name: "zj", display_name: "住建-泛行业应用", status: "actived" },
      ],
      total: 3,
      page: 1,
    });
    const user = userEvent.setup();
    renderWithI18n(
      <RdcloudRepoPicker connectionId="conn-1" open onOpenChange={vi.fn()} />,
    );
    await screen.findByText("zzzhhw/oms-hw");

    await user.click(document.getElementById("rdcloud-project")!);
    const list = within(document.querySelector("[cmdk-list]")!);
    expect(list.getAllByText("智慧城市事业部项目集")).toHaveLength(1);
    expect(list.getAllByText("住建-泛行业应用")).toHaveLength(1);
    expect(list.getByRole("option", { name: "智慧城市事业部项目集" })).toBeInTheDocument();
    expect(list.queryAllByText("└ 智慧城市事业部项目集")).toHaveLength(0);
    expect(document.querySelectorAll("[cmdk-group-heading]")).toHaveLength(0);

    await user.click(screen.getByRole("option", { name: "智慧城市事业部项目集" }));
    await waitFor(() =>
      expect(mockListRepositories).toHaveBeenLastCalledWith("ws-1", "conn-1", {
        project_id: "44024",
        search: "",
        page: 1,
        page_size: 100,
      }),
    );
  });

  it("surfaces the upstream error reason in the toast", async () => {
    mockListProjects.mockRejectedValue(
      new Error("failed to list active 研发云 projects: 请求太频繁 (apiLimit)"),
    );
    renderWithI18n(
      <RdcloudRepoPicker connectionId="conn-1" open onOpenChange={vi.fn()} />,
    );
    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith("Failed to load projects：请求太频繁 (apiLimit)"),
    );
  });

  it("debounces repository search and loads additional pages", async () => {
    const user = userEvent.setup({ delay: 0 });
    renderWithI18n(
      <RdcloudRepoPicker connectionId="conn-1" open onOpenChange={vi.fn()} />,
    );
    await screen.findByText("zzzhhw/oms-hw");
    expect(mockListRepositories).toHaveBeenCalledTimes(1);

    await user.type(screen.getByLabelText("Search repositories"), "oms");
    // Typing several characters within the debounce window fires only one request.
    expect(mockListRepositories).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(mockListRepositories).toHaveBeenCalledTimes(2));
  });

  it("loads the next page of repositories on demand", async () => {
    mockListRepositories
      .mockResolvedValueOnce({
        repositories: [
          {
            id: 477819,
            full_name: "zzzhhw/iotc",
            name: "iotc",
            display_name: "iotc",
            project_id: 105799,
            clone_url: EXISTING_URL,
          },
        ],
        total: 2,
        page: 1,
        page_count: 2,
      })
      .mockResolvedValueOnce({
        repositories: [
          {
            id: 477820,
            full_name: "zzzhhw/oms-hw",
            name: "oms-hw",
            display_name: "oms-hw",
            project_id: 105799,
            clone_url: "https://code.srdcloud.cn/zzzhhw/oms-hw.git",
          },
        ],
        total: 2,
        page: 2,
        page_count: 2,
      });
    const user = userEvent.setup();
    renderWithI18n(
      <RdcloudRepoPicker connectionId="conn-1" open onOpenChange={vi.fn()} />,
    );
    expect(await screen.findByText("zzzhhw/iotc")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Load more" }));
    expect(await screen.findByText("zzzhhw/oms-hw")).toBeInTheDocument();
    expect(mockListRepositories).toHaveBeenLastCalledWith("ws-1", "conn-1", {
      project_id: "105799",
      search: "",
      page: 2,
      page_size: 100,
    });
  });
});
