ALTER TABLE public.cover_art_original_request_budget
    DROP CONSTRAINT cover_art_original_request_last_failure_shape,
    DROP COLUMN last_failure_reason,
    DROP COLUMN last_failure_stage,
    DROP COLUMN last_failure_http_status,
    DROP COLUMN last_failure_duration_ms,
    DROP COLUMN last_failure_duration_basis;
