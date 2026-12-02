-- The site relay a registration arrived through (ADR-0022), as an identity
-- key, or NULL for a direct one. Shown to the admin; it grants nothing.
ALTER TABLE registrations ADD COLUMN via_relay text;
