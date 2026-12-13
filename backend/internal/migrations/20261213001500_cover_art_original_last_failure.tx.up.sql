-- Exact observation from the last settled debit in the current budget epoch.
-- Leave earlier rows unknown; stop reasons do not prove a wire outcome.
ALTER TABLE public.cover_art_original_request_budget
    ADD COLUMN last_failure_reason text,
    ADD COLUMN last_failure_stage text,
    ADD COLUMN last_failure_http_status integer,
    ADD COLUMN last_failure_duration_ms integer,
    ADD COLUMN last_failure_duration_basis text,
    ADD CONSTRAINT cover_art_original_request_last_failure_shape CHECK (
        (last_failure_reason IS NULL AND last_failure_stage IS NULL
            AND last_failure_http_status IS NULL AND last_failure_duration_ms IS NULL
            AND last_failure_duration_basis IS NULL)
        OR
        (last_failure_reason IS NOT NULL AND original_id <> '' AND state <> 'succeeded'
            AND last_failure_reason IN ('http_deadline', 'http_status', 'network_error',
                'cancelled', 'invalid_response', 'write_error', 'deadline_exceeded')
            AND (last_failure_stage IS NULL OR last_failure_stage IN ('http_request', 'processing_response'))
            AND (last_failure_http_status IS NULL OR last_failure_http_status BETWEEN 200 AND 299
                OR last_failure_http_status BETWEEN 400 AND 599)
            AND ((last_failure_duration_ms IS NULL AND last_failure_duration_basis IS NULL)
                OR (last_failure_duration_ms IS NOT NULL AND last_failure_duration_basis IS NOT NULL
                    AND last_failure_duration_ms BETWEEN 0 AND 86400000
                    AND last_failure_duration_basis IN ('http_exchange', 'response_body')))));
