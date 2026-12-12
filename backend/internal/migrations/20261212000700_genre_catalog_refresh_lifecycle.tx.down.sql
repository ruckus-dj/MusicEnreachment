ALTER TABLE public.genre_catalog
    ADD COLUMN refresh_request jsonb NOT NULL DEFAULT '{"status":"idle"}'::jsonb,
    ADD CONSTRAINT genre_catalog_refresh_request_check CHECK (jsonb_typeof(refresh_request) = 'object');

UPDATE public.genre_catalog
SET refresh_request = jsonb_strip_nulls(jsonb_build_object(
    'status', refresh_status,
    'job_id', refresh_job_id,
    'operation_id', refresh_operation_id,
    'token', refresh_token,
    'configuration_identity', refresh_configuration_identity,
    'started_identity', refresh_started_identity
));

ALTER TABLE public.genre_catalog
    DROP COLUMN refresh_started_identity,
    DROP COLUMN refresh_configuration_identity,
    DROP COLUMN refresh_token,
    DROP COLUMN refresh_operation_id,
    DROP COLUMN refresh_job_id,
    DROP COLUMN refresh_status;
