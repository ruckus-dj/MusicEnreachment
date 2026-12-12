ALTER TABLE public.genre_catalog
    ADD COLUMN refresh_status text NOT NULL DEFAULT 'idle',
    ADD COLUMN refresh_job_id bigint,
    ADD COLUMN refresh_operation_id uuid,
    ADD COLUMN refresh_token text,
    ADD COLUMN refresh_configuration_identity text,
    ADD COLUMN refresh_started_identity text;

UPDATE public.genre_catalog
SET refresh_status = refresh_request->>'status',
    refresh_job_id = (refresh_request->>'job_id')::bigint,
    refresh_operation_id = (refresh_request->>'operation_id')::uuid,
    refresh_token = refresh_request->>'token',
    refresh_configuration_identity = refresh_request->>'configuration_identity',
    refresh_started_identity = refresh_request->>'started_identity';

-- Delivery and operation IDs are retained even after those records disappear,
-- so recovery can recognize and settle an orphaned request.
ALTER TABLE public.genre_catalog
    ADD CONSTRAINT genre_catalog_refresh_status_check
        CHECK (refresh_status IN ('idle', 'queued', 'running', 'finished')),
    ADD CONSTRAINT genre_catalog_refresh_delivery_check
        CHECK (refresh_status NOT IN ('queued', 'running') OR (
            refresh_job_id IS NOT NULL AND refresh_job_id > 0
            AND refresh_operation_id IS NOT NULL
            AND refresh_operation_id <> '00000000-0000-0000-0000-000000000000'
            AND refresh_token IS NOT NULL AND refresh_token <> ''
        )),
    DROP COLUMN refresh_request;
