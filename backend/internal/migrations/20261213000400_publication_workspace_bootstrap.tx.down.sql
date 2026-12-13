LOCK TABLE public.publication_workspace IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.publication_workspace WHERE directory_created) THEN
        RAISE EXCEPTION 'cannot discard live publication workspace bootstrap checkpoints';
    END IF;
END;
$$;

ALTER TABLE public.publication_workspace
    DROP CONSTRAINT publication_workspace_marker_checkpoint,
    DROP COLUMN marker_mtime,
    DROP COLUMN marker_size_bytes,
    DROP COLUMN directory_created;
