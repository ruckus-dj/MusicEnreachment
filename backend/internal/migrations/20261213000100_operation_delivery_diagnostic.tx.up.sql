CREATE TABLE public.operation_delivery_diagnostic (
    operation_id uuid PRIMARY KEY REFERENCES public.operation(id) ON DELETE CASCADE,
    operation_attempt integer NOT NULL CHECK (operation_attempt > 0),
    river_job_id bigint NOT NULL CHECK (river_job_id > 0),
    river_attempt integer NOT NULL CHECK (river_attempt > 0),
    river_attempted_at timestamptz NOT NULL,
    provider_execution_epoch integer CHECK (provider_execution_epoch > 0),
    business_failed boolean NOT NULL,
    terminal_failure boolean NOT NULL,
    facts jsonb NOT NULL CHECK (jsonb_typeof(facts) = 'object' AND octet_length(facts::text) <= 2048),
    CHECK (provider_execution_epoch IS NULL OR (business_failed AND terminal_failure))
);
