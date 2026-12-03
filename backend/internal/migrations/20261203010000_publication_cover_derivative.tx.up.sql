-- Legacy value receipts predate the immutable derivative cache and cannot be
-- backfilled safely: their transform version and ready/unusable outcome were
-- never recorded. This is a clean-dev-branch migration; refuse to invent one.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.publication_attempt_cover_input
        WHERE state = 'value'
    ) THEN
        RAISE EXCEPTION 'retained publication attempt cover receipts predate publication cover derivatives';
    END IF;
END $$;
--bun:split
-- One immutable, reusable embeddable-cover result per original byte digest and
-- named transform version. A missing row means the derivative is still pending;
-- a ready row carries the exact PNG bytes and a matching digest/size, while an
-- unusable row deliberately carries no bytes so retries do not repeat native
-- work for a permanently rejected source.
CREATE TABLE public.publication_cover_derivative (
    original_sha256 bytea NOT NULL,
    transform_version integer NOT NULL,
    state text NOT NULL,
    png_bytes bytea,
    png_sha256 bytea,
    png_size bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT publication_cover_derivative_pkey PRIMARY KEY (original_sha256, transform_version),
    CONSTRAINT publication_cover_derivative_original_check CHECK (octet_length(original_sha256) = 32),
    CONSTRAINT publication_cover_derivative_version_check CHECK (transform_version > 0),
    CONSTRAINT publication_cover_derivative_state_check CHECK (state = ANY (ARRAY['ready'::text, 'unusable'::text])),
    CONSTRAINT publication_cover_derivative_tuple_check CHECK (
        (
            (state = 'ready'::text)
            AND (png_bytes IS NOT NULL)
            AND (octet_length(png_bytes) > 0)
            AND (png_sha256 IS NOT NULL)
            AND (octet_length(png_sha256) = 32)
            AND (png_sha256 = sha256(png_bytes))
            AND (png_size IS NOT NULL)
            AND (png_size = octet_length(png_bytes))
            AND (png_size > 0)
        )
        OR (
            (state = 'unusable'::text)
            AND (png_bytes IS NULL)
            AND (png_sha256 IS NULL)
            AND (png_size IS NULL)
        )
    )
);
--bun:split
-- A derivative is a completed transform. INSERT ... ON CONFLICT DO NOTHING is
-- the only writer path; concurrent cross-process work must never replace an
-- already published result, including unusable ones.
CREATE FUNCTION public.reject_publication_cover_derivative_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'publication cover derivatives are immutable';
END;
$$;
--bun:split
CREATE TRIGGER publication_cover_derivative_immutable
    BEFORE UPDATE OR DELETE ON public.publication_cover_derivative
    FOR EACH ROW EXECUTE FUNCTION public.reject_publication_cover_derivative_mutation();
--bun:split
-- The receipt points at the exact derivative it used. The version stays nullable
-- only so legacy fixtures written before this migration remain valid at the SQL
-- level; admission requires a value for new receipts.
ALTER TABLE public.publication_attempt_cover_input
    ADD COLUMN cover_transform_version integer;
--bun:split
ALTER TABLE public.publication_attempt_cover_input
    ADD CONSTRAINT publication_attempt_cover_input_version_check
        CHECK (cover_transform_version IS NULL OR cover_transform_version > 0);
--bun:split
ALTER TABLE public.publication_attempt_cover_input
    ADD CONSTRAINT publication_attempt_cover_input_cover_derivative_fkey
        FOREIGN KEY (image_sha256, cover_transform_version)
        REFERENCES public.publication_cover_derivative (original_sha256, transform_version);
