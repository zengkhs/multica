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
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@multica/ui/components/ui/select";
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

const REPOSITORY_PAGE_SIZE = 50;

/**
 * Picks 研发云 repositories from the projects the deployment's capability-open
 * account can see and adds the chosen clone URLs to the workspace repo list.
 * Repositories already present (same URL) are shown as added and skipped.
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
  const [repositories, setRepositories] = useState<RdcloudRepository[]>([]);
  const [repositoriesLoading, setRepositoriesLoading] = useState(false);
  const [search, setSearch] = useState("");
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
    api
      .listRdcloudProjects(wsId, connectionId)
      .then((resp) => {
        if (cancelled) return;
        setProjects(resp.projects);
        // Always start from the first project of this connection: keeping the
        // previous project id would leave the Select showing an id that is not
        // in the new list (and fetch repositories for a foreign project).
        setProjectId(resp.projects[0]?.id ?? "");
      })
      .catch(() => {
        if (!cancelled) toast.error(t(($) => $.vcs.rdcloud_projects_failed));
      })
      .finally(() => {
        if (!cancelled) setProjectsLoading(false);
      });
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, connectionId, wsId]);

  // Load repositories of the selected project, filtered by the search box.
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
        search,
        page: 1,
        page_size: REPOSITORY_PAGE_SIZE,
      })
      .then((resp) => {
        if (seq === requestSeq.current) setRepositories(resp.repositories);
      })
      .catch(() => {
        if (seq === requestSeq.current) {
          toast.error(t(($) => $.vcs.rdcloud_repositories_failed));
        }
      })
      .finally(() => {
        if (seq === requestSeq.current) setRepositoriesLoading(false);
      });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, projectId, search, connectionId, wsId]);

  const existingURLs = useMemo(
    () =>
      new Set(
        (workspace?.repos ?? []).map((repo) => repo.url.trim().toLowerCase()),
      ),
    [workspace],
  );

  const toggle = (repository: RdcloudRepository, checked: boolean) => {
    setSelected((current) => {
      const next = new Map(current);
      if (checked) next.set(repository.full_name, repository);
      else next.delete(repository.full_name);
      return next;
    });
  };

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
            <Select
              items={projects.map((project) => ({
                value: project.id,
                label: project.display_name || project.name || project.id,
              }))}
              value={projectId}
              onValueChange={(value) => {
                if (value != null) setProjectId(String(value));
              }}
            >
              <SelectTrigger id="rdcloud-project" className="w-full" disabled={projectsLoading}>
                <SelectValue placeholder={t(($) => $.vcs.rdcloud_project_placeholder)} />
              </SelectTrigger>
              <SelectContent align="start" alignItemWithTrigger={false}>
                {projects.map((project) => (
                  <SelectItem key={project.id} value={project.id}>
                    {project.display_name || project.name || project.id}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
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
