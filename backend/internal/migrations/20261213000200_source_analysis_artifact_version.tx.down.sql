DO $$
BEGIN
    LOCK TABLE source_analysis_artifact IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM source_analysis_artifact WHERE staged_size_bytes IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot discard retained source analysis artifact versions';
    END IF;
END
$$;

ALTER TABLE source_analysis_artifact
    DROP CONSTRAINT source_analysis_artifact_staged_version_check,
    DROP COLUMN staged_size_bytes,
    DROP COLUMN staged_mtime,
    ADD COLUMN file_witness jsonb,
    ADD CONSTRAINT source_analysis_artifact_file_witness_check CHECK (file_witness IS NULL OR jsonb_typeof(file_witness) = 'object');
