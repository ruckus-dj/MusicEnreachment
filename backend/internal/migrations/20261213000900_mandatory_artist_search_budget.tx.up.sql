-- The budget belongs to the provider operation, not to any individual River
-- delivery. Replacing the job or expiring a claim must not replenish it.
ALTER TABLE public.operation
    ADD COLUMN mandatory_artist_search boolean NOT NULL DEFAULT false,
    ADD COLUMN mandatory_artist_search_attempts integer NOT NULL DEFAULT 0,
    ADD COLUMN mandatory_artist_search_retry_at timestamp with time zone,
    ADD COLUMN mandatory_artist_search_last_charged_epoch bigint,
    ADD CONSTRAINT operation_mandatory_artist_search_budget_check CHECK (
        ((mandatory_artist_search_attempts = 0 AND mandatory_artist_search_last_charged_epoch IS NULL)
            OR (mandatory_artist_search_attempts BETWEEN 1 AND 3
                AND mandatory_artist_search_last_charged_epoch IS NOT NULL
                AND mandatory_artist_search_last_charged_epoch BETWEEN 1 AND provider_execution_epoch))
        AND (NOT mandatory_artist_search OR kind = 'provider_artist_search')
        AND (mandatory_artist_search
            OR (mandatory_artist_search_attempts = 0 AND mandatory_artist_search_retry_at IS NULL))
    );

-- Existing admitted operations keep their scope even if their dependency is
-- already terminal or missing. A same-key operation is not the frozen owner.
UPDATE public.operation child SET mandatory_artist_search=true
FROM public.matching_acquisition acquisition
JOIN public.matching_run run ON run.id=acquisition.run_id
CROSS JOIN LATERAL (
    SELECT acquisition.intent->'initial_provider_inputs'->0->>'operation_id' AS operation_id
) initial
WHERE run.immutable_plan->>'intent'='automatic_artist_acquisition'
    AND run.immutable_plan->>'mode'='automatic'
    AND child.kind='provider_artist_search'
    AND child.id=CASE WHEN pg_input_is_valid(initial.operation_id, 'uuid') THEN initial.operation_id::uuid END
    AND child.id::text=initial.operation_id;
