-- Reverse of 841: drop srdcloud webhook data first so the tightened
-- CHECK constraints can be re-added without violating them.
--
--   1. Delete srdcloud deliveries (rows whose provider only exists because
--      of this migration).
--   2. Fold srdcloud triggers back to 'generic' — the trigger row itself
--      stays usable, it just returns to the unsigned generic ingress
--      route (/api/webhooks/autopilots/{token}).
--   3. Restore the 093-era two-value constraints.

DELETE FROM webhook_delivery WHERE provider = 'srdcloud';

UPDATE autopilot_trigger SET provider = 'generic' WHERE provider = 'srdcloud';

ALTER TABLE autopilot_trigger
    DROP CONSTRAINT autopilot_trigger_provider_check;

ALTER TABLE autopilot_trigger
    ADD CONSTRAINT autopilot_trigger_provider_check
        CHECK (provider IN ('generic', 'github'));

ALTER TABLE webhook_delivery
    DROP CONSTRAINT webhook_delivery_provider_check;

ALTER TABLE webhook_delivery
    ADD CONSTRAINT webhook_delivery_provider_check
        CHECK (provider IN ('generic', 'github'));
