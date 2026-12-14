-- Tracks committed middleware changes to the delivery diagnostic slot,
-- not operation authority or a durable result.
ALTER TABLE public.operation
    ADD COLUMN delivery_diagnostic_revision bigint NOT NULL DEFAULT 0 CHECK (delivery_diagnostic_revision >= 0);
