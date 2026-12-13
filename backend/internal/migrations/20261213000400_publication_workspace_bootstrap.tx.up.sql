-- Registration alone does not establish that either filesystem create succeeded.
ALTER TABLE public.publication_workspace
    ADD COLUMN directory_created boolean NOT NULL DEFAULT false,
    ADD COLUMN marker_size_bytes bigint,
    ADD COLUMN marker_mtime timestamptz,
    ADD CONSTRAINT publication_workspace_marker_checkpoint CHECK (
        (marker_size_bytes IS NULL AND marker_mtime IS NULL)
        OR (directory_created AND marker_size_bytes IS NOT NULL AND marker_size_bytes >= 0 AND marker_mtime IS NOT NULL)
    );
