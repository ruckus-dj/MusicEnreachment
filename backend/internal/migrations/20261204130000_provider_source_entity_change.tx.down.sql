DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM provider_source_entity_change) THEN
        RAISE EXCEPTION 'cannot discard retained provider source entity changes';
    END IF;
END
$$;

DROP TABLE provider_source_entity_change;
ALTER TABLE provider_response_cache
    DROP CONSTRAINT provider_response_cache_accepted_payload_check,
    DROP COLUMN accepted_payload_sha256,
    DROP COLUMN accepted_generation;
ALTER TABLE provider_source_entity
    DROP CONSTRAINT provider_source_entity_content_revision_check,
    DROP COLUMN last_successful_check_at,
    DROP COLUMN content_revision;
