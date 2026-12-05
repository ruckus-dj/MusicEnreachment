ALTER TABLE provider_source_entity
    ADD COLUMN content_revision bigint,
    ADD COLUMN last_successful_check_at timestamptz,
    ADD CONSTRAINT provider_source_entity_content_revision_check CHECK (
        (content_revision IS NULL AND last_successful_check_at IS NULL)
        OR (content_revision IS NOT NULL AND content_revision > 0 AND last_successful_check_at IS NOT NULL)
    );

ALTER TABLE provider_response_cache
    ADD COLUMN accepted_generation bigint,
    ADD COLUMN accepted_payload_sha256 bytea,
    ADD CONSTRAINT provider_response_cache_accepted_payload_check CHECK (
        (accepted_generation IS NULL AND accepted_payload_sha256 IS NULL)
        OR (accepted_generation IS NOT NULL AND accepted_generation > 0
            AND accepted_payload_sha256 IS NOT NULL AND octet_length(accepted_payload_sha256) = 32)
    );

CREATE TABLE provider_source_entity_change (
    provider_source_id uuid NOT NULL,
    entity_kind text NOT NULL,
    provider_key text NOT NULL,
    content_revision bigint NOT NULL CHECK (content_revision > 0),
    changed_at timestamptz NOT NULL,
    PRIMARY KEY (provider_source_id, entity_kind, provider_key, content_revision),
    FOREIGN KEY (provider_source_id, entity_kind, provider_key)
        REFERENCES provider_source_entity (provider_source_id, entity_kind, provider_key) ON DELETE CASCADE
);
