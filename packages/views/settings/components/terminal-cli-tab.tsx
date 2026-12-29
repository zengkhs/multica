"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import { Alert, AlertDescription } from "@multica/ui/components/ui/alert";
import { Button } from "@multica/ui/components/ui/button";
import { Card, CardContent } from "@multica/ui/components/ui/card";
import { Checkbox } from "@multica/ui/components/ui/checkbox";
import { Input } from "@multica/ui/components/ui/input";
import { Textarea } from "@multica/ui/components/ui/textarea";
import {
  api,
  type CliConfigResponse,
  type CliCustomProviderModel,
  type CliCustomProviderView,
  type RuntimeCLIOption,
} from "@multica/core/api";
import { useT } from "../../i18n";
import { SettingsSection, SettingsTab } from "./settings-layout";

const EMPTY_CONFIG: CliConfigResponse = {
  enabled: false,
  cli: "opencode",
  available_clis: [],
  available_models: [],
  available_mcps: [],
  selection: { models: [], mcps: [] },
  custom_providers: [],
  version: 0,
  applied_version: 0,
  last_error: "",
};

interface ProviderDraft {
  name: string;
  label: string;
  base_url: string;
  api_key: string;
  api_key_mask: string;
  has_api_key: boolean;
  models_text: string;
}

function modelsToText(models: CliCustomProviderModel[]): string {
  return models
    .map((model) => (model.name && model.name !== model.id ? `${model.id}=${model.name}` : model.id))
    .join("\n");
}

function textToModels(text: string): CliCustomProviderModel[] {
  return text
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean)
    .map((line) => {
      const index = line.indexOf("=");
      if (index > 0) {
        return { id: line.slice(0, index).trim(), name: line.slice(index + 1).trim() };
      }
      return { id: line, name: "" };
    })
    .filter((model) => model.id.length > 0);
}

function draftFromView(provider: CliCustomProviderView): ProviderDraft {
  return {
    name: provider.name,
    label: provider.label,
    base_url: provider.base_url,
    api_key: "",
    api_key_mask: provider.api_key_mask ?? "",
    has_api_key: provider.has_api_key,
    models_text: modelsToText(provider.models ?? []),
  };
}

function emptyDraft(): ProviderDraft {
  return {
    name: "",
    label: "",
    base_url: "",
    api_key: "",
    api_key_mask: "",
    has_api_key: false,
    models_text: "",
  };
}

function toggle(list: string[], value: string): string[] {
  return list.includes(value)
    ? list.filter((item) => item !== value)
    : [...list, value];
}

/**
 * One-click gateway setup for the CLIs installed in the user's runtime host.
 * The host already owns a credential-gateway virtual key; this page only
 * chooses which gateway models and MCP servers to write into each configurable
 * CLI's config. Built-in CLIs that already receive the gateway catalog natively
 * are shown read-only.
 */
export function TerminalCliTab() {
  const { t } = useT("settings");
  const [config, setConfig] = useState<CliConfigResponse>(EMPTY_CONFIG);
  const [selectedCLI, setSelectedCLI] = useState("opencode");
  const [models, setModels] = useState<string[]>([]);
  const [mcps, setMcps] = useState<string[]>([]);
  const [providers, setProviders] = useState<ProviderDraft[]>([]);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [loadError, setLoadError] = useState("");
  const pollRef = useRef<number | null>(null);

  const applyResponse = useCallback((next: CliConfigResponse) => {
    setConfig(next);
    setSelectedCLI(
      next.available_clis.some((item) => item.id === next.cli)
        ? next.cli
        : (next.available_clis[0]?.id ?? next.cli),
    );
    setModels(next.selection?.models ?? []);
    setMcps(next.selection?.mcps ?? []);
    setProviders((next.custom_providers ?? []).map(draftFromView));
  }, []);

  const load = useCallback(async (cli: string) => {
    try {
      applyResponse(await api.getCliConfig(cli));
      setLoadError("");
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoading(false);
    }
  }, [applyResponse]);

  useEffect(() => {
    void load("opencode");
  }, [load]);

  // The save returns before the runtime-host daemon has applied the version;
  // poll for the applied result without overwriting in-progress checkbox edits.
  useEffect(() => {
    if (pollRef.current !== null) {
      window.clearInterval(pollRef.current);
      pollRef.current = null;
    }
    if (!config.enabled || config.version <= config.applied_version) return;
    let ticks = 0;
    pollRef.current = window.setInterval(() => {
      ticks += 1;
      if (ticks > 24) {
        if (pollRef.current !== null) window.clearInterval(pollRef.current);
        pollRef.current = null;
        return;
      }
      void api
        .getCliConfig(selectedCLI)
        .then((next) => {
          setConfig((prev) =>
            next.cli === prev.cli &&
            next.version === prev.version &&
            next.applied_version === prev.applied_version &&
            next.last_error === prev.last_error
              ? prev
              : next,
          );
        })
        .catch(() => {});
    }, 5000);
    return () => {
      if (pollRef.current !== null) window.clearInterval(pollRef.current);
      pollRef.current = null;
    };
  }, [config.enabled, config.version, config.applied_version, selectedCLI]);

  const handleSave = useCallback(async () => {
    setSaving(true);
    try {
      applyResponse(
        await api.updateCliConfig(
          {
            models,
            mcps,
            custom_providers: providers.map((provider) => ({
              name: provider.name.trim(),
              label: provider.label.trim(),
              base_url: provider.base_url.trim(),
              api_key: provider.api_key.trim(),
              models: textToModels(provider.models_text),
            })),
          },
          selectedCLI,
        ),
      );
      setLoadError("");
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
    }
  }, [applyResponse, mcps, models, providers, selectedCLI]);

  const updateProvider = useCallback((index: number, patch: Partial<ProviderDraft>) => {
    setProviders((prev) =>
      prev.map((item, itemIndex) => (itemIndex === index ? { ...item, ...patch } : item)),
    );
  }, []);

  const handleRevoke = useCallback(async () => {
    setSaving(true);
    try {
      applyResponse(await api.revokeCliConfig(selectedCLI));
      setLoadError("");
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
    }
  }, [applyResponse, selectedCLI]);

  const handleSelectCLI = useCallback((cli: string) => {
    if (cli === selectedCLI) return;
    setSelectedCLI(cli);
    setLoading(true);
    void load(cli);
  }, [load, selectedCLI]);

  const pending = config.version > config.applied_version;
  const allModels = config.available_models;
  const allMcps = config.available_mcps.map((item) => item.slug);
  const currentCLIOption: RuntimeCLIOption | undefined = config.available_clis.find(
    (item) => item.id === config.cli,
  );
  const configurable = currentCLIOption?.configurable ?? false;
  const builtin = currentCLIOption?.builtin ?? false;
  const hasConfigurableCLI = config.available_clis.some((item) => item.configurable);

  const cliLabel = (id: string) => {
    if (id === "opencode") return t(($) => $.terminal_cli.cli_opencode);
    if (id === "codefree-o") return t(($) => $.terminal_cli.cli_codefree_o);
    return id;
  };

  return (
    <SettingsTab
      title={t(($) => $.terminal_cli.title)}
      description={t(($) => $.terminal_cli.description)}
      scope="account"
    >
      <SettingsSection>
        {!config.enabled ? (
          <Alert>
            <AlertDescription>{t(($) => $.terminal_cli.disabled)}</AlertDescription>
          </Alert>
        ) : (
          <div className="space-y-4">
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-caption text-muted-foreground">
                {t(($) => $.terminal_cli.cli_selector)}
              </span>
              {config.available_clis.map((option) => (
                <Button
                  key={option.id}
                  type="button"
                  size="sm"
                  variant={option.id === selectedCLI ? "secondary" : "outline"}
                  onClick={() => handleSelectCLI(option.id)}
                >
                  {cliLabel(option.id)}
                  <span className="ml-1.5 text-caption text-muted-foreground">
                    {option.configurable
                      ? t(($) => $.terminal_cli.cli_configurable)
                      : t(($) => $.terminal_cli.cli_builtin)}
                  </span>
                </Button>
              ))}
            </div>

            {loadError ? (
              <Alert variant="destructive">
                <AlertDescription>
                  {t(($) => $.terminal_cli.load_failed)}: {loadError}
                </AlertDescription>
              </Alert>
            ) : null}
            {config.catalog_error ? (
              <Alert>
                <AlertDescription>
                  {t(($) => $.terminal_cli.catalog_error)}: {config.catalog_error}
                </AlertDescription>
              </Alert>
            ) : null}
            {config.last_error ? (
              <Alert variant="destructive">
                <AlertDescription>
                  {t(($) => $.terminal_cli.last_error)}: {config.last_error}
                </AlertDescription>
              </Alert>
            ) : null}
            {config.host_status && config.host_status !== "active" ? (
              <Alert>
                <AlertDescription>{t(($) => $.terminal_cli.no_host)}</AlertDescription>
              </Alert>
            ) : hasConfigurableCLI ? null : (
              <Alert>
                <AlertDescription>
                  {t(($) => $.terminal_cli.no_configurable_cli)}
                </AlertDescription>
              </Alert>
            )}

            {builtin ? (
              <Card>
                <CardContent className="space-y-2">
                  <p className="text-sm">{t(($) => $.terminal_cli.builtin_note)}</p>
                  <p className="text-caption text-muted-foreground">
                    {t(($) => $.terminal_cli.models)}: {allModels.length} ·{" "}
                    {t(($) => $.terminal_cli.mcps)}: {allMcps.length}
                  </p>
                </CardContent>
              </Card>
            ) : configurable ? (
              <>
                <div className="text-caption text-muted-foreground">
                  {pending
                    ? t(($) => $.terminal_cli.pending)
                    : t(($) => $.terminal_cli.applied)}
                  {config.version > 0 ? ` · v${config.applied_version}/${config.version}` : ""}
                </div>

                <Card>
                  <CardContent className="space-y-3">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-sm font-medium">
                        {t(($) => $.terminal_cli.models)}
                      </span>
                      <div className="flex items-center gap-2">
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          disabled={loading || allModels.length === 0}
                          onClick={() => setModels([...allModels])}
                        >
                          {t(($) => $.terminal_cli.select_all)}
                        </Button>
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          disabled={saving || models.length === 0}
                          onClick={() => setModels([])}
                        >
                          {t(($) => $.terminal_cli.clear)}
                        </Button>
                      </div>
                    </div>
                    {allModels.length === 0 ? (
                      <p className="text-caption text-muted-foreground">
                        {t(($) => $.terminal_cli.empty)}
                      </p>
                    ) : (
                      <div className="grid gap-2">
                        {allModels.map((model) => (
                          <label
                            key={model}
                            className="flex cursor-pointer items-center gap-2 text-sm"
                          >
                            <Checkbox
                              checked={models.includes(model)}
                              onCheckedChange={() => setModels((prev) => toggle(prev, model))}
                            />
                            <span className="min-w-0 break-all">{model}</span>
                          </label>
                        ))}
                      </div>
                    )}
                  </CardContent>
                </Card>

                <Card>
                  <CardContent className="space-y-3">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-sm font-medium">
                        {t(($) => $.terminal_cli.mcps)}
                      </span>
                      <div className="flex items-center gap-2">
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          disabled={loading || allMcps.length === 0}
                          onClick={() => setMcps([...allMcps])}
                        >
                          {t(($) => $.terminal_cli.select_all)}
                        </Button>
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          disabled={saving || mcps.length === 0}
                          onClick={() => setMcps([])}
                        >
                          {t(($) => $.terminal_cli.clear)}
                        </Button>
                      </div>
                    </div>
                    {allMcps.length === 0 ? (
                      <p className="text-caption text-muted-foreground">
                        {t(($) => $.terminal_cli.empty)}
                      </p>
                    ) : (
                      <div className="grid gap-2">
                        {config.available_mcps.map((server) => (
                          <label
                            key={server.slug}
                            className="flex cursor-pointer items-center gap-2 text-sm"
                          >
                            <Checkbox
                              checked={mcps.includes(server.slug)}
                              onCheckedChange={() => setMcps((prev) => toggle(prev, server.slug))}
                            />
                            <span className="min-w-0">
                              <span className="font-medium">{server.name}</span>
                              {server.name !== server.slug ? (
                                <span className="ml-1.5 text-caption text-muted-foreground">
                                  {server.slug}
                                </span>
                              ) : null}
                            </span>
                          </label>
                        ))}
                      </div>
                    )}
                  </CardContent>
                </Card>

                <Card>
                  <CardContent className="space-y-3">
                    <div className="flex items-start justify-between gap-2">
                      <div className="space-y-1">
                        <div className="text-sm font-medium">
                          {t(($) => $.terminal_cli.custom_providers)}
                        </div>
                        <p className="text-caption text-muted-foreground">
                          {t(($) => $.terminal_cli.custom_providers_desc)}
                        </p>
                      </div>
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        disabled={loading || saving || providers.length >= 8}
                        onClick={() => setProviders((prev) => [...prev, emptyDraft()])}
                      >
                        {t(($) => $.terminal_cli.add_provider)}
                      </Button>
                    </div>
                    {providers.length === 0 ? (
                      <p className="text-caption text-muted-foreground">
                        {t(($) => $.terminal_cli.custom_providers_empty)}
                      </p>
                    ) : (
                      <div className="space-y-3">
                        {providers.map((provider, index) => (
                          <div
                            key={index}
                            className="space-y-2 rounded-md border border-border p-3"
                          >
                            <div className="flex items-center justify-between gap-2">
                              <span className="text-sm font-medium">
                                {provider.name || t(($) => $.terminal_cli.provider_new)}
                              </span>
                              <Button
                                type="button"
                                variant="ghost"
                                size="sm"
                                disabled={saving}
                                onClick={() =>
                                  setProviders((prev) =>
                                    prev.filter((_, itemIndex) => itemIndex !== index),
                                  )
                                }
                              >
                                {t(($) => $.terminal_cli.provider_remove)}
                              </Button>
                            </div>
                            <div className="grid gap-2 sm:grid-cols-2">
                              <label className="space-y-1">
                                <span className="text-caption text-muted-foreground">
                                  {t(($) => $.terminal_cli.provider_name)}
                                </span>
                                <Input
                                  value={provider.name}
                                  // eslint-disable-next-line no-restricted-syntax -- technical example provider ID
                                  placeholder="my-provider"
                                  onChange={(event) =>
                                    updateProvider(index, { name: event.target.value })
                                  }
                                />
                              </label>
                              <label className="space-y-1">
                                <span className="text-caption text-muted-foreground">
                                  {t(($) => $.terminal_cli.provider_label)}
                                </span>
                                <Input
                                  value={provider.label}
                                  // eslint-disable-next-line no-restricted-syntax -- example label matching the provider ID
                                  placeholder="My Provider"
                                  onChange={(event) =>
                                    updateProvider(index, { label: event.target.value })
                                  }
                                />
                              </label>
                              <label className="space-y-1 sm:col-span-2">
                                <span className="text-caption text-muted-foreground">
                                  {t(($) => $.terminal_cli.provider_base_url)}
                                </span>
                                <Input
                                  value={provider.base_url}
                                  placeholder="https://api.example.com/v1"
                                  onChange={(event) =>
                                    updateProvider(index, { base_url: event.target.value })
                                  }
                                />
                              </label>
                              <label className="space-y-1 sm:col-span-2">
                                <span className="text-caption text-muted-foreground">
                                  {t(($) => $.terminal_cli.provider_api_key)}
                                </span>
                                <Input
                                  type="password"
                                  value={provider.api_key}
                                  placeholder={
                                    provider.has_api_key && provider.api_key_mask
                                      ? `${provider.api_key_mask} · ${t(($) => $.terminal_cli.provider_api_key_keep)}`
                                      : t(($) => $.terminal_cli.provider_api_key_keep)
                                  }
                                  onChange={(event) =>
                                    updateProvider(index, { api_key: event.target.value })
                                  }
                                />
                              </label>
                              <label className="space-y-1 sm:col-span-2">
                                <span className="text-caption text-muted-foreground">
                                  {t(($) => $.terminal_cli.provider_models)}
                                </span>
                                <Textarea
                                  rows={3}
                                  value={provider.models_text}
                                  // eslint-disable-next-line no-restricted-syntax -- technical example model IDs
                                  placeholder={"model-a\nmodel-b=Display Name"}
                                  onChange={(event) =>
                                    updateProvider(index, { models_text: event.target.value })
                                  }
                                />
                              </label>
                            </div>
                          </div>
                        ))}
                      </div>
                    )}
                  </CardContent>
                </Card>

                <div className="flex items-center gap-2">
                  <Button
                    type="button"
                    disabled={loading || saving}
                    onClick={() => void handleSave()}
                  >
                    {saving ? t(($) => $.terminal_cli.applying) : t(($) => $.terminal_cli.apply)}
                  </Button>
                  <Button
                    type="button"
                    variant="outline"
                    disabled={loading || saving || config.version === 0}
                    onClick={() => void handleRevoke()}
                  >
                    {t(($) => $.terminal_cli.revoke)}
                  </Button>
                </div>
              </>
            ) : null}
          </div>
        )}
      </SettingsSection>
    </SettingsTab>
  );
}
