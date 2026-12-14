-- Count only replays committed for an operation, not ordinary cache reads.
ALTER TABLE public.provider_response_cache
    ADD COLUMN delivery_replay_count bigint NOT NULL DEFAULT 0 CHECK (delivery_replay_count >= 0);

-- The last committed delivery result is a receipt, not terminal authority.
-- It remains valid when a retry advances the attempt or execution epoch.
ALTER TABLE public.operation
    ADD COLUMN provider_result_epoch bigint,
    ADD COLUMN provider_result_order bigint,
    ADD COLUMN provider_result_generation bigint,
    ADD COLUMN provider_result_digest bytea,
    ADD COLUMN provider_result_kind text,
    ADD COLUMN provider_result_revision bigint NOT NULL DEFAULT 0,
    ADD CONSTRAINT operation_provider_result_check CHECK ((
        (provider_result_revision = 0
            AND provider_result_epoch IS NULL
            AND provider_result_order IS NULL
            AND provider_result_generation IS NULL
            AND provider_result_digest IS NULL
            AND provider_result_kind IS NULL)
        OR
        (provider_result_revision > 0
            AND provider_result_epoch BETWEEN 1 AND provider_execution_epoch
            AND provider_result_order > 0
            AND provider_result_generation > 0
            AND octet_length(provider_result_digest) = 32
            AND provider_result_kind IN ('response', 'discovery', 'issue'))
    ) IS TRUE);
