CREATE TABLE library_recording_search_result (
    operation_id uuid PRIMARY KEY REFERENCES operation(id) ON DELETE CASCADE,
    provider_id uuid NOT NULL REFERENCES provider(id),
    provider_source_id uuid NOT NULL REFERENCES provider_source(id),
    configuration_identity text NOT NULL,
    cache_key text NOT NULL,
    payload jsonb NOT NULL CHECK (jsonb_typeof(payload) = 'object')
);
