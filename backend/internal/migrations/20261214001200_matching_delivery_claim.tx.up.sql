-- Records the last matching_run.execution_epoch claimed by this delivery,
-- even after consumption. It is not a revision or ownership field.
ALTER TABLE public.matching_delivery
    ADD COLUMN claimed_execution_epoch bigint CHECK (claimed_execution_epoch > 0),
    ADD COLUMN claimed_attempted_at timestamptz CHECK (claimed_attempted_at IS NULL OR claimed_execution_epoch IS NOT NULL);
