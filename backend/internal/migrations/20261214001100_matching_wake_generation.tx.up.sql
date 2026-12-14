-- Counts provider wake requests, including coalesced requests.
-- It is neither the execution owner nor the delivery cursor.
ALTER TABLE public.matching_run
    ADD COLUMN provider_wake_generation bigint NOT NULL DEFAULT 0 CHECK (provider_wake_generation >= 0);
