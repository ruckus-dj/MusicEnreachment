-- No payload or unlink intent is inferred for an existing registration.
ALTER TABLE public.publication_workspace
    ADD COLUMN cleanup_phase text NOT NULL DEFAULT 'pending',
    ADD COLUMN payload_file_name text,
    ADD COLUMN payload_size_bytes bigint,
    ADD COLUMN payload_mtime timestamptz,
    ADD COLUMN payload_sha256 text,
    ADD CONSTRAINT publication_workspace_payload_receipt CHECK (
        (payload_file_name IS NULL AND payload_size_bytes IS NULL AND payload_mtime IS NULL AND payload_sha256 IS NULL)
        OR (payload_file_name IS NOT NULL AND octet_length(payload_file_name) BETWEEN 1 AND 255
            AND lower(payload_file_name) NOT IN ('.', '..', '.writer') AND payload_file_name !~ '[/\\:]'
            AND payload_size_bytes IS NOT NULL AND payload_size_bytes >= 0
            AND payload_mtime IS NOT NULL AND isfinite(payload_mtime)
            AND payload_sha256 IS NOT NULL AND payload_sha256 ~ '^[0-9a-f]{64}$')
    ),
    ADD CONSTRAINT publication_workspace_cleanup_phase CHECK (
        cleanup_phase IN ('pending', 'payload_unlink', 'marker_unlink')
        AND (cleanup_phase <> 'payload_unlink' OR payload_file_name IS NOT NULL)
    );

CREATE INDEX publication_workspace_cleanup_page_idx ON public.publication_workspace(kind, id);

CREATE INDEX track_publication_attempt_workspace_path_idx ON public.track_publication_attempt(
    (prepared_candidate->>'output_path'), (prepared_candidate->>'directory_name')
) WHERE prepared_candidate IS NOT NULL;
