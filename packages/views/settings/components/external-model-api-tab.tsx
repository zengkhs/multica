"use client";

import { useCallback, useEffect, useState } from "react";
import { Alert, AlertDescription } from "@multica/ui/components/ui/alert";
import { Button } from "@multica/ui/components/ui/button";
import { Card, CardContent } from "@multica/ui/components/ui/card";
import { copyText } from "@multica/ui/lib/clipboard";
import { api, type ExternalModelAPIResponse } from "@multica/core/api";
import { useT } from "../../i18n";
import { SettingsSection, SettingsTab } from "./settings-layout";

/**
 * Account-level OpenAI-compatible model endpoint backed by the credential
 * gateway. Its virtual key is separate from the runtime host key and is not
 * tied to any CLI one-click apply flow.
 */
export function ExternalModelAPITab() {
  const { t } = useT("settings");
  const [externalAPI, setExternalAPI] = useState<ExternalModelAPIResponse | null>(null);
  const [revealedKey, setRevealedKey] = useState("");
  const [externalBusy, setExternalBusy] = useState(false);
  const [externalError, setExternalError] = useState("");
  const [copiedValue, setCopiedValue] = useState("");
  const [showSnippet, setShowSnippet] = useState(false);

  useEffect(() => {
    void api
      .getExternalModelAPI()
      .then((next) => setExternalAPI(next))
      .catch(() => setExternalAPI(null));
  }, []);

  const handleRotateExternal = useCallback(async () => {
    setExternalBusy(true);
    try {
      const next = await api.rotateExternalModelAPI();
      setExternalAPI(next);
      setRevealedKey(next.virtual_key ?? "");
      setExternalError("");
    } catch (err) {
      setExternalError(err instanceof Error ? err.message : String(err));
    } finally {
      setExternalBusy(false);
    }
  }, []);

  const handleRevokeExternal = useCallback(async () => {
    setExternalBusy(true);
    try {
      const next = await api.revokeExternalModelAPI();
      setExternalAPI(next);
      setRevealedKey("");
      setExternalError("");
    } catch (err) {
      setExternalError(err instanceof Error ? err.message : String(err));
    } finally {
      setExternalBusy(false);
    }
  }, []);

  const handleCopy = useCallback(async (value: string) => {
    if (!(await copyText(value))) {
      setExternalError(t(($) => $.terminal_cli.external_api_copy_failed));
      return;
    }
    setExternalError("");
    setCopiedValue(value);
    window.setTimeout(() => setCopiedValue((prev) => (prev === value ? "" : prev)), 1500);
  }, [t]);

  return (
    <SettingsTab
      title={t(($) => $.terminal_cli.external_api_title)}
      description={t(($) => $.terminal_cli.external_api_desc)}
      scope="account"
    >
      <SettingsSection>
        <Card>
          <CardContent className="space-y-3">
            {externalError ? (
              <Alert variant="destructive">
                <AlertDescription>{externalError}</AlertDescription>
              </Alert>
            ) : null}

            {externalAPI?.enabled ? (
              <div className="flex flex-wrap items-center justify-end gap-2">
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={externalBusy}
                  onClick={() => void handleRotateExternal()}
                >
                  {externalAPI.has_key
                    ? t(($) => $.terminal_cli.external_api_rotate)
                    : t(($) => $.terminal_cli.external_api_create)}
                </Button>
                {externalAPI.has_key ? (
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    disabled={externalBusy}
                    onClick={() => void handleRevokeExternal()}
                  >
                    {t(($) => $.terminal_cli.external_api_revoke)}
                  </Button>
                ) : null}
              </div>
            ) : null}

            {externalAPI?.enabled ? (
              <div className="space-y-2">
                <div className="flex flex-wrap items-center gap-2 text-sm">
                  <span className="text-caption text-muted-foreground">
                    {t(($) => $.terminal_cli.external_api_base_url)}
                  </span>
                  <code className="min-w-0 break-all">{externalAPI.base_url}</code>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    onClick={() => void handleCopy(externalAPI.base_url)}
                  >
                    {copiedValue === externalAPI.base_url
                      ? t(($) => $.terminal_cli.external_api_copied)
                      : t(($) => $.terminal_cli.external_api_copy)}
                  </Button>
                </div>

                <div className="text-caption text-muted-foreground">
                  {t(($) => $.terminal_cli.external_api_models)}:{" "}
                  {externalAPI.models.join(", ")}
                </div>
                <div className="text-caption text-muted-foreground">
                  {t(($) => $.terminal_cli.external_api_rate_limit)}:{" "}
                  {externalAPI.rate_limit_per_minute}
                </div>

                {externalAPI.has_key ? (
                  <div className="space-y-1">
                    <div className="flex flex-wrap items-center gap-2 text-sm">
                      <span className="text-caption text-muted-foreground">
                        {t(($) => $.terminal_cli.external_api_api_key)}
                      </span>
                      <code className="min-w-0 break-all">
                        {revealedKey || externalAPI.key_mask}
                      </code>
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        disabled={!revealedKey}
                        onClick={() => void handleCopy(revealedKey)}
                      >
                        {copiedValue === revealedKey && revealedKey
                          ? t(($) => $.terminal_cli.external_api_copied)
                          : t(($) => $.terminal_cli.external_api_copy)}
                      </Button>
                      {revealedKey ? (
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          onClick={() => setRevealedKey("")}
                        >
                          {t(($) => $.terminal_cli.external_api_hide)}
                        </Button>
                      ) : null}
                    </div>
                    <p className="text-caption text-muted-foreground">
                      {t(($) => $.terminal_cli.external_api_key_hint)}
                    </p>
                  </div>
                ) : null}

                <div>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    onClick={() => setShowSnippet((prev) => !prev)}
                  >
                    {t(($) => $.terminal_cli.external_api_example)}
                  </Button>
                  {showSnippet ? (
                    <pre className="mt-2 overflow-x-auto rounded-md border border-border bg-muted/40 p-3 text-caption">
                      <code>
                        {[
                          "# curl",
                          `curl ${externalAPI.base_url}/chat/completions \\`,
                          '  -H "Authorization: Bearer $MULTICA_MODEL_API_KEY" \\',
                          '  -H "Content-Type: application/json" \\',
                          `  -d '{"model":"${externalAPI.models[0] ?? "MODEL"}","messages":[{"role":"user","content":"hi"}]}'`,
                          "",
                          "# ~/.config/opencode/opencode.json",
                          "{",
                          '  "providers": {',
                          '    "multica-gateway": {',
                          `      "settings": { "baseURL": "${externalAPI.base_url}", "apiKey": "{env:MULTICA_MODEL_API_KEY}" },`,
                          `      "models": { "${externalAPI.models[0] ?? "MODEL"}": { "modelID": "${externalAPI.models[0] ?? "MODEL"}" } }`,
                          "    }",
                          "  }",
                          "}",
                        ].join("\n")}
                      </code>
                    </pre>
                  ) : null}
                </div>
              </div>
            ) : null}

            <p className="text-caption text-muted-foreground">
              {t(($) => $.terminal_cli.external_api_security)}
            </p>
          </CardContent>
        </Card>
      </SettingsSection>
    </SettingsTab>
  );
}
