LOCK TABLE public.publication_workspace IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.publication_workspace WHERE cleanup_phase <> 'pending' OR payload_file_name IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot discard live publication workspace cleanup authority';
    END IF;
END;
$$;

DROP INDEX public.publication_workspace_cleanup_page_idx;
DROP INDEX public.track_publication_attempt_workspace_path_idx;

ALTER TABLE public.publication_workspace
    DROP CONSTRAINT publication_workspace_cleanup_phase,
    DROP CONSTRAINT publication_workspace_payload_receipt,
    DROP COLUMN payload_sha256,
    DROP COLUMN payload_mtime,
    DROP COLUMN payload_size_bytes,
    DROP COLUMN payload_file_name,
    DROP COLUMN cleanup_phase;
