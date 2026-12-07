-- Central srdcloud token lifecycle (migration 782).
--
-- The SSO handler originally assumed Multica sessions do not outlive the
-- provider access token. That is deliberately no longer true: the access
-- token lives ~30 minutes while Multica sessions last days, and run-mode
-- codefree-o never refreshes anything itself. The server therefore owns the
-- ONE token lineage per bound account (the vendor rotates the refresh token
-- on every refresh, so two parallel refreshers would invalidate each other).
-- RunRdcloudTokenRefresher keeps the pair alive daily — well inside the
-- 7-day sliding refresh window — and shortly before access-token expiry,
-- persisting each rotated refresh token immediately.
--
-- status: 'active' = the lineage is usable; 'expired' = the provider
-- rejected the refresh and only a fresh srdcloud sign-in can restore it.
-- The UI asks for re-authentication without signing the user out of Multica.
-- last_refresh_at doubles as the daily keep-alive clock.
ALTER TABLE rdcloud_identity
    ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'active',
    ADD COLUMN IF NOT EXISTS last_refresh_at TIMESTAMPTZ;