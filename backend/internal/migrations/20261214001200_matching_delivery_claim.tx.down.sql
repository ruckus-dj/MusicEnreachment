-- Drop only delivery claim history; execution ownership remains on matching_run.
ALTER TABLE public.matching_delivery DROP COLUMN claimed_attempted_at, DROP COLUMN claimed_execution_epoch;
