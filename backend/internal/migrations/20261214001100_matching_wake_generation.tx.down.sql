-- Drop only the counter; keep the run and its execution and delivery state.
ALTER TABLE public.matching_run DROP COLUMN provider_wake_generation;
