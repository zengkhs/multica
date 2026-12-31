"use client";

import { useEffect, useMemo, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { Button } from "@multica/ui/components/ui/button";
import { Checkbox } from "@multica/ui/components/ui/checkbox";
import { Input } from "@multica/ui/components/ui/input";
import { Label } from "@multica/ui/components/ui/label";
import { Badge } from "@multica/ui/components/ui/badge";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@multica/ui/components/ui/dialog";
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from "@multica/ui/components/ui/popover";
import {
  Command,
  CommandGroup,
  CommandInput,
  CommandItem,
  CommandList,
} from "@multica/ui/components/ui/command";
import { CheckIcon, ChevronDownIcon } from "@multica/ui/icons";
import { useWorkspaceId } from "@multica/core/hooks";
import { useCurrentWorkspace } from "@multica/core/paths";
import { workspaceKeys } from "@multica/core/workspace/queries";
import { api } from "@multica/core/api";
import type {
  RdcloudProject,
  RdcloudRepository,
  Workspace,
  WorkspaceRepo,
} from "@multica/core/types";
import { useT } from "../../i18n";

const REPOSITORY_PAGE_SIZE = 100;
const REPOSITORY_SEARCH_DEBOUNCE_MS = 250;

function projectStorageKey(wsId: string, connectionId: string): string {
  return `multica:rdcloud_picker_project:${wsId}:${connectionId}`;
}

function readStoredProjectId(key: string): string {
  if (typeof window === "undefined") return "";
  try {
    return window.localStorage.getItem(key) ?? "";
  } catch {
    return "";
  }
}

function writeStoredProjectId(key: string, projectId: string): void {
  if (typeof window === "undefined") return;
  try {
    window.localStorage.setItem(key, projectId);
  } catch {
    // Storage can be unavailable (private mode / quota); remembering the
    // selection is best-effort and must never block the picker.
  }
}

type ProjectGroup = {
  key: string;
  title: string;
  parent?: RdcloudProject;
  children: RdcloudProject[];
};

function projectLabel(project: RdcloudProject): string {
  return project.display_name || project.name || project.id;
}

function groupProjects(projects: RdcloudProject[]): ProjectGroup[] {
  const groups = new Map<string, ProjectGroup>();
  for (const project of projects) {
    const key = project.parent_project_id || project.id;
    let group = groups.get(key);
    if (!group) {
      group = {
        key,
        title: project.parent_project_display_name || projectLabel(project),
        children: [],
      };
      groups.set(key, group);
    }
    if (project.id === key) {
      group.parent = project;
      group.title = projectLabel(project);
    } else {
      group.children.push(project);
    }
  }
  for (const group of groups.values()) {
    group.children.sort((a, b) =>
      projectLabel(a).localeCompare(projectLabel(b), "zh-Hans"),
    );
  }
  return [...groups.values()].sort((a, b) => a.title.localeCompare(b.title, "zh-Hans"));
}

function filterProjects(projects: RdcloudProject[], query: string): RdcloudProject[] {
  const q = query.trim().toLowerCase();
  if (!q) return projects;
  return projects.filter((project) =>
    [project.display_name, project.name, project.parent_project_display_name, project.id]
      .some((value) => value?.toLowerCase().includes(q)),
  );
}

/**
 * Picks active 研发云 repositories from the projects the signed-in user belongs
 * to and adds the chosen clone URLs to the workspace repo list. Repositories
 * already present (same URL) are shown as added and skipped.
 */
export function RdcloudRepoPicker({
  connectionId,
  open,
  onOpenChange,
}: {
  connectionId: string;
  open: boolean;
  onOpenChange: (open: boolean) => void;
}) {
  const { t } = useT("settings");
  const wsId = useWorkspaceId();
  const workspace = useCurrentWorkspace();
  const queryClient = useQueryClient();

  const [projects, setProjects] = useState<RdcloudProject[]>([]);
  const [projectsLoading, setProjectsLoading] = useState(false);
  const [projectId, setProjectId] = useState("");
  const [projectPickerOpen, setProjectPickerOpen] = useState(false);
  const [projectSearch, setProjectSearch] = useState("");
  const [repositories, setRepositories] = useState<RdcloudRepository[]>([]);
  const [repositoriesLoading, setRepositoriesLoading] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [page, setPage] = useState(1);
  const [pageCount, setPageCount] = useState(1);
  const [search, setSearch] = useState("");
  const [debouncedSearch, setDebouncedSearch] = useState("");
  const [selected, setSelected] = useState<Map<string, RdcloudRepository>>(new Map());
  const [saving, setSaving] = useState(false);
  const requestSeq = useRef(0);

  // Load projects whenever the dialog opens; reset the selection so a previous
  // pick cannot leak into a different connection.
  useEffect(() => {
    if (!open || !connectionId) return;
    let cancelled = false;
    setProjectsLoading(true);
    setSelected(new Map());
    setSearch("");
    setDebouncedSearch("");
    setProjectSearch("");
    setProjectPickerOpen(false);
    setRepositories([]);
    setPage(1);
    setPageCount(1);
    api
      .listRdcloudProjects(wsId, connectionId)
      .then((resp) => {
        if (cancelled) return;
        setProjects(resp.projects);
        // Restore the last project picked for this connection when it is still
        // in the list; otherwise start from the first project. Keeping a stale
        // project id would leave the picker showing an id absent from the new
        // list (and fetch repositories for a foreign project).
        const storageKey = projectStorageKey(wsId, connectionId);
        const stored = readStoredProjectId(storageKey);
        const remembered = stored && resp.projects.some((project) => project.id === stored);
        const initialId = remembered ? stored : (resp.projects[0]?.id ?? "");
        setProjectId(initialId);
        if (initialId) writeStoredProjectId(storageKey, initialId);
      })
      .catch((e) => {
        if (!cancelled) reportApiError(t(($) => $.vcs.rdcloud_projects_failed), e);
      })
      .finally(() => {
        if (!cancelled) setProjectsLoading(false);
      });
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, connectionId, wsId]);

  useEffect(() => {
    const timer = window.setTimeout(
      () => setDebouncedSearch(search.trim()),
      REPOSITORY_SEARCH_DEBOUNCE_MS,
    );
    return () => window.clearTimeout(timer);
  }, [search]);

  // Load repositories of the selected project, filtered by the debounced search.
  useEffect(() => {
    if (!open || !projectId) {
      setRepositories([]);
      return;
    }
    const seq = ++requestSeq.current;
    setRepositoriesLoading(true);
    api
      .listRdcloudRepositories(wsId, connectionId, {
        project_id: projectId,
        search: debouncedSearch,
        page: 1,
        page_size: REPOSITORY_PAGE_SIZE,
      })
      .then((resp) => {
        if (seq === requestSeq.current) {
          setRepositories(resp.repositories);
          setPage(1);
          setPageCount(resp.page_count || 1);
        }
      })
      .catch((e) => {
        if (seq === requestSeq.current) {
          reportApiError(t(($) => $.vcs.rdcloud_repositories_failed), e);
        }
      })
      .finally(() => {
        if (seq === requestSeq.current) setRepositoriesLoading(false);
      });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, projectId, debouncedSearch, connectionId, wsId]);

  const existingURLs = useMemo(
    () =>
      new Set(
        (workspace?.repos ?? []).map((repo) => repo.url.trim().toLowerCase()),
      ),
    [workspace],
  );

  const groupedProjects = useMemo(
    () => groupProjects(filterProjects(projects, projectSearch)),
    [projects, projectSearch],
  );
  const selectedProject = projects.find((project) => project.id === projectId);

  const selectProject = (id: string) => {
    setProjectId(id);
    writeStoredProjectId(projectStorageKey(wsId, connectionId), id);
    setProjectSearch("");
    setProjectPickerOpen(false);
  };

  const reportApiError = (fallback: string, error: unknown) => {
    const message = error instanceof Error ? error.message.trim() : "";
    // Server messages are prefixed with "failed to <action>: "; show the
    // upstream reason itself so users know what actually went wrong.
    const detail = message.includes(": ") ? message.slice(message.indexOf(": ") + 2) : message;
    toast.error(detail ? `${fallback}：${detail}` : fallback);
  };

  const toggle = (repository: RdcloudRepository, checked: boolean) => {
    setSelected((current) => {
      const next = new Map(current);
      if (checked) next.set(repository.full_name, repository);
      else next.delete(repository.full_name);
      return next;
    });
  };

  async function loadMore() {
    if (!projectId || loadingMore || page >= pageCount) return;
    const seq = requestSeq.current;
    const nextPage = page + 1;
    setLoadingMore(true);
    try {
      const resp = await api.listRdcloudRepositories(wsId, connectionId, {
        project_id: projectId,
        search: debouncedSearch,
        page: nextPage,
        page_size: REPOSITORY_PAGE_SIZE,
      });
      if (seq === requestSeq.current) {
        setRepositories((current) => [...current, ...resp.repositories]);
        setPage(nextPage);
        setPageCount(resp.page_count || nextPage);
      }
    } catch (e) {
      if (seq === requestSeq.current) {
        reportApiError(t(($) => $.vcs.rdcloud_repositories_failed), e);
      }
    } finally {
      setLoadingMore(false);
    }
  }

  async function addSelected() {
    if (!workspace || selected.size === 0 || saving) return;
    const existing = workspace.repos ?? [];
    const known = new Set(existing.map((repo) => repo.url.trim().toLowerCase()));
    const additions: WorkspaceRepo[] = [];
    for (const repository of selected.values()) {
      const url = repository.clone_url?.trim();
      if (!url || known.has(url.toLowerCase())) continue;
      known.add(url.toLowerCase());
      additions.push({
        url,
        ...(repository.description?.trim()
          ? { description: repository.description.trim() }
          : {}),
      });
    }
    if (additions.length === 0) {
      onOpenChange(false);
      return;
    }
    setSaving(true);
    try {
      const updated = await api.updateWorkspace(workspace.id, {
        repos: [...existing, ...additions],
      });
      queryClient.setQueryData(
        workspaceKeys.list(),
        (old: Workspace[] | undefined) =>
          old?.map((item) => (item.id === updated.id ? updated : item)),
      );
      toast.success(t(($) => $.vcs.rdcloud_added));
      setSelected(new Map());
      onOpenChange(false);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : t(($) => $.vcs.rdcloud_add_failed));
    } finally {
      setSaving(false);
    }
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next && !saving) onOpenChange(false);
      }}
    >
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{t(($) => $.vcs.rdcloud_picker_title)}</DialogTitle>
          <DialogDescription>{t(($) => $.vcs.rdcloud_picker_description)}</DialogDescription>
        </DialogHeader>
        {/* min-w-0: DialogContent is a grid, and without it the nowrap repo
            names/descriptions below raise the auto column's min-content width
            past the dialog, clipping the select, the list and the footer. */}
        <div className="min-w-0 space-y-3">
          <div className="space-y-1.5">
            <Label htmlFor="rdcloud-project">{t(($) => $.vcs.rdcloud_project_label)}</Label>
            <Popover open={projectPickerOpen} onOpenChange={setProjectPickerOpen}>
              <PopoverTrigger
                id="rdcloud-project"
                role="combobox"
                disabled={projectsLoading}
                className="flex h-8 w-full min-w-0 items-center justify-between gap-1.5 rounded-input border border-input bg-transparent px-2.5 py-2 text-body whitespace-nowrap transition-colors outline-none hover:border-ring/70 hover:bg-muted/50 focus-visible:border-ring focus-visible:ring-1 focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-50"
              >
                <span className="min-w-0 truncate">
                  {selectedProject
                    ? projectLabel(selectedProject)
                    : t(($) => $.vcs.rdcloud_project_placeholder)}
                </span>
                <ChevronDownIcon className="size-4 shrink-0 text-muted-foreground" />
              </PopoverTrigger>
              <PopoverContent align="start" className="w-72 max-w-[calc(100vw-2rem)] p-0">
                <Command shouldFilter={false}>
                  <CommandInput
                    aria-label={t(($) => $.vcs.rdcloud_project_search_placeholder)}
                    placeholder={t(($) => $.vcs.rdcloud_project_search_placeholder)}
                    value={projectSearch}
                    onValueChange={setProjectSearch}
                  />
                  <CommandList className="max-h-60">
                    {groupedProjects.length === 0 ? (
                      <p className="px-3 py-6 text-center text-caption text-muted-foreground">
                        {t(($) => $.vcs.rdcloud_no_matching_projects)}
                      </p>
                    ) : (
                      groupedProjects.map((group) => {
                        const parent = group.parent;
                        return (
                          <CommandGroup
                            key={group.key}
                            value={group.key}
                            heading={
                              parent || group.children.length === 0
                                ? undefined
                                : group.title
                            }
                          >
                            {parent ? (
                              <CommandItem
                                value={parent.id}
                                onSelect={() => selectProject(parent.id)}
                                className="min-w-0 gap-1.5 py-1 text-caption font-medium text-muted-foreground data-selected:text-menu-item-hover-foreground"
                              >
                                <CheckIcon
                                  className={`size-3.5 shrink-0 ${parent.id === projectId ? "opacity-100" : "opacity-0"}`}
                                />
                                <span className="min-w-0 truncate">
                                  {projectLabel(parent)}
                                </span>
                              </CommandItem>
                            ) : null}
                            {group.children.map((project) => (
                              <CommandItem
                                key={project.id}
                                value={project.id}
                                onSelect={() => selectProject(project.id)}
                                className="min-w-0 gap-2"
                              >
                                <CheckIcon
                                  className={`size-3.5 shrink-0 ${project.id === projectId ? "opacity-100" : "opacity-0"}`}
                                />
                                <span className="min-w-0 truncate pl-2 text-caption">
                                  └ {projectLabel(project)}
                                </span>
                              </CommandItem>
                            ))}
                          </CommandGroup>
                        );
                      })
                    )}
                  </CommandList>
                </Command>
              </PopoverContent>
            </Popover>
          </div>
          <Input
            aria-label={t(($) => $.vcs.rdcloud_search_placeholder)}
            placeholder={t(($) => $.vcs.rdcloud_search_placeholder)}
            value={search}
            onChange={(event) => setSearch(event.target.value)}
          />
          <div className="max-h-72 min-w-0 divide-y overflow-x-hidden overflow-y-auto rounded-md border">
            {projectsLoading || repositoriesLoading ? (
              <p className="px-3 py-6 text-center text-caption text-muted-foreground">
                {t(($) => $.vcs.rdcloud_loading)}
              </p>
            ) : projects.length === 0 ? (
              <p className="px-3 py-6 text-center text-caption text-muted-foreground">
                {t(($) => $.vcs.rdcloud_no_projects)}
              </p>
            ) : repositories.length === 0 ? (
              <p className="px-3 py-6 text-center text-caption text-muted-foreground">
                {t(($) => $.vcs.rdcloud_no_repositories)}
              </p>
            ) : (
              repositories.map((repository) => {
                const added = existingURLs.has(repository.clone_url.trim().toLowerCase());
                return (
                  <label
                    key={repository.id}
                    htmlFor={`rdcloud-repository-${repository.id}`}
                    className="flex min-w-0 items-start gap-3 px-3 py-2.5"
                  >
                    <Checkbox
                      id={`rdcloud-repository-${repository.id}`}
                      checked={added || selected.has(repository.full_name)}
                      disabled={added}
                      onCheckedChange={(checked) => toggle(repository, checked === true)}
                      className="mt-0.5"
                    />
                    <span className="min-w-0 flex-1 space-y-0.5">
                      <span className="flex min-w-0 items-center gap-2">
                        <span className="min-w-0 truncate text-body font-medium">
                          {repository.full_name}
                        </span>
                        {added ? (
                          <Badge variant="outline" className="shrink-0">
                            {t(($) => $.vcs.rdcloud_added_badge)}
                          </Badge>
                        ) : null}
                      </span>
                      {repository.description ? (
                        <span className="block truncate text-caption text-muted-foreground">
                          {repository.description}
                        </span>
                      ) : null}
                    </span>
                  </label>
                );
              })
            )}
          </div>
          {page < pageCount && !repositoriesLoading ? (
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="w-full"
              disabled={loadingMore}
              onClick={() => void loadMore()}
            >
              {t(($) => $.vcs.rdcloud_load_more)}
            </Button>
          ) : null}
        </div>
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            onClick={() => onOpenChange(false)}
            disabled={saving}
          >
            {t(($) => $.vcs.disconnect_confirm_cancel)}
          </Button>
          <Button
            type="button"
            onClick={() => void addSelected()}
            disabled={saving || selected.size === 0}
          >
            {t(($) => $.vcs.rdcloud_add_selected)}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
