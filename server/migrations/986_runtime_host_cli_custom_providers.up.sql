-- Custom OpenAI-compatible model providers for one-click CLI configuration.
--
-- Stored as a JSON array of {name, label, base_url, api_key, models:[{id,name}]}
-- next to the gateway selection. The whole document is delivered to the
-- runtime-host daemon on the next heartbeat and written by the CLI helper into
-- the managed provider entries; the API masks api_key on read.
ALTER TABLE runtime_host_cli_config
    ADD COLUMN IF NOT EXISTS custom_providers JSONB NOT NULL DEFAULT '[]'::jsonb;
