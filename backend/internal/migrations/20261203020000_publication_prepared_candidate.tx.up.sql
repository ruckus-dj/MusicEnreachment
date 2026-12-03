ALTER TABLE public.track_publication_attempt
    ADD COLUMN prepared_candidate jsonb;

ALTER TABLE public.track_publication_attempt
    ADD CONSTRAINT track_publication_attempt_prepared_candidate_object CHECK (
        prepared_candidate IS NULL OR (
            jsonb_typeof(prepared_candidate) = 'object'
            AND prepared_candidate ?& ARRAY[
                'directory_name', 'file_name', 'output_identity', 'directory_identity',
                'file_identity', 'result', 'inputs_digest'
            ]
            AND (prepared_candidate - ARRAY[
                'directory_name', 'file_name', 'output_identity', 'directory_identity',
                'file_identity', 'result', 'inputs_digest'
            ]) = '{}'::jsonb
            AND jsonb_typeof(prepared_candidate -> 'directory_name') = 'string'
            AND jsonb_typeof(prepared_candidate -> 'file_name') = 'string'
            AND jsonb_typeof(prepared_candidate -> 'output_identity') = 'object'
            AND jsonb_typeof(prepared_candidate -> 'directory_identity') = 'object'
            AND jsonb_typeof(prepared_candidate -> 'file_identity') = 'object'
            AND jsonb_typeof(prepared_candidate -> 'result') = 'object'
            AND jsonb_typeof(prepared_candidate -> 'inputs_digest') = 'string'
            AND (prepared_candidate ->> 'directory_name') ~
                '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
            AND (prepared_candidate ->> 'file_name') <> ''
            AND (prepared_candidate ->> 'file_name') NOT IN ('.', '..')
            AND length(prepared_candidate ->> 'file_name') <= 255
            AND position('/' in (prepared_candidate ->> 'file_name')) = 0
            AND position(chr(92) in (prepared_candidate ->> 'file_name')) = 0
            AND (prepared_candidate ->> 'inputs_digest') ~ '^[0-9a-f]{64}$'
        )
    );
