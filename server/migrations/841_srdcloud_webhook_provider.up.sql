-- SRD Cloud (研发云) webhook triggers: extend the closed provider value
-- space on both tables that carry one, so a trigger can be created with
-- provider='srdcloud' and its deliveries can record the same provider.
--
-- The srdcloud provider receives CloudEvents 1.0 batch pushes from the
-- SRD Cloud message center on a dedicated public route
-- (/api/webhooks/srdcloud/{token}) and does no signature verification
-- (the push contract carries no auth headers — the token in the URL path
-- is the credential), so signature_status stays 'not_required'.
--
-- Constraint names are the PostgreSQL inline-default names minted by 093
-- (<table>_<column>_check); no later migration touched them.

ALTER TABLE autopilot_trigger
    DROP CONSTRAINT autopilot_trigger_provider_check;

ALTER TABLE autopilot_trigger
    ADD CONSTRAINT autopilot_trigger_provider_check
        CHECK (provider IN ('generic', 'github', 'srdcloud'));

ALTER TABLE webhook_delivery
    DROP CONSTRAINT webhook_delivery_provider_check;

ALTER TABLE webhook_delivery
    ADD CONSTRAINT webhook_delivery_provider_check
        CHECK (provider IN ('generic', 'github', 'srdcloud'));
