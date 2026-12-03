-- Interrupted Cover Art Archive original downloads may keep a verified prefix
-- so a later attempt can resume with a strict Range request. This table never
-- participates in front or gallery readiness: only ReadCoverArtArchiveFront and
-- ReadCoverArtArchiveImage expose cached originals.
CREATE TABLE public.cover_art_archive_resume (
    release_mbid uuid NOT NULL,
    image_id text NOT NULL,
    mime text NOT NULL,
    etag text NOT NULL,
    total_size_bytes bigint NOT NULL,
    data bytea NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT cover_art_archive_resume_pkey PRIMARY KEY (release_mbid, image_id, mime),
    CONSTRAINT cover_art_archive_resume_image_id_check CHECK ((image_id ~ '^[1-9][0-9]*$'::text)),
    CONSTRAINT cover_art_archive_resume_mime_check CHECK ((mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text]))),
    CONSTRAINT cover_art_archive_resume_etag_check CHECK ((etag ~ '^"[^"]{1,250}"$'::text)),
    CONSTRAINT cover_art_archive_resume_size_check CHECK ((total_size_bytes > 0) AND (total_size_bytes <= 67108864)),
    CONSTRAINT cover_art_archive_resume_data_check CHECK ((octet_length(data) > 0) AND (octet_length(data) < total_size_bytes)),
    CONSTRAINT cover_art_archive_resume_release_fkey FOREIGN KEY (release_mbid) REFERENCES public.cover_art_archive_release(release_mbid) ON DELETE CASCADE
);
--bun:split
CREATE INDEX cover_art_archive_resume_updated_at_idx ON public.cover_art_archive_resume (updated_at);
