LOCK TABLE public.provider_response_cache IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.operation IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.operation WHERE provider_result_revision > 0)
        OR EXISTS (SELECT 1 FROM public.provider_response_cache WHERE delivery_replay_count > 0) THEN
        RAISE EXCEPTION 'cannot discard retained provider delivery results';
    END IF;
END;
$$;

ALTER TABLE public.provider_response_cache DROP COLUMN delivery_replay_count;

ALTER TABLE public.operation
    DROP CONSTRAINT operation_provider_result_check,
    DROP COLUMN provider_result_epoch,
    DROP COLUMN provider_result_order,
    DROP COLUMN provider_result_generation,
    DROP COLUMN provider_result_digest,
    DROP COLUMN provider_result_kind,
    DROP COLUMN provider_result_revision;
