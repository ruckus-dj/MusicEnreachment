ALTER TABLE public.track_publication_attempt
    ADD COLUMN prepared_lyrics jsonb;

ALTER TABLE public.track_publication_attempt
    ADD CONSTRAINT track_publication_attempt_prepared_lyrics_object CHECK (
        prepared_lyrics IS NULL OR (
            jsonb_typeof(prepared_lyrics) = 'object'
            AND prepared_lyrics ?& ARRAY['source', 'lyrics', 'sha256', 'warning_code']
            AND jsonb_typeof(prepared_lyrics -> 'source') = 'string'
            AND jsonb_typeof(prepared_lyrics -> 'lyrics') = 'string'
            AND jsonb_typeof(prepared_lyrics -> 'sha256') = 'string'
            AND jsonb_typeof(prepared_lyrics -> 'warning_code') = 'string'
        )
    );
