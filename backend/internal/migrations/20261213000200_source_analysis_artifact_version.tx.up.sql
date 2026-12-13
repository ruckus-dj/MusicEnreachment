-- Neither the source version nor the old native witness records the staged
-- file's version. Leave legacy rows without proof rather than backfilling it.
ALTER TABLE source_analysis_artifact
    DROP CONSTRAINT source_analysis_artifact_file_witness_check,
    DROP COLUMN file_witness,
    ADD COLUMN staged_size_bytes bigint,
    ADD COLUMN staged_mtime timestamptz,
    ADD CONSTRAINT source_analysis_artifact_staged_version_check CHECK (
        (staged_size_bytes IS NULL AND staged_mtime IS NULL)
        OR (staged_size_bytes IS NOT NULL AND staged_mtime IS NOT NULL
            AND staged_size_bytes = source_size_bytes AND state <> 'acquiring')
    );
