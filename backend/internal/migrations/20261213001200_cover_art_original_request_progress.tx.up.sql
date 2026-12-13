-- A representation's high-water survives both resume expiry and replacement.
-- A budget has at most one initial seed, then at most one new witness per
-- charged partial settlement.
CREATE TABLE public.cover_art_original_request_progress (
    release_mbid uuid NOT NULL,
    original_id text NOT NULL CHECK (original_id <> ''),
    mime text NOT NULL CHECK (mime IN ('image/png', 'image/jpeg')),
    etag text COLLATE "C" NOT NULL CHECK (
        octet_length(etag) BETWEEN 3 AND 252 AND etag ~ '^"[^"[:cntrl:] ]+"$'),
    total_size_bytes bigint NOT NULL CHECK (total_size_bytes <= 67108864),
    confirmed_prefix_bytes bigint NOT NULL CHECK (
        confirmed_prefix_bytes > 0 AND confirmed_prefix_bytes < total_size_bytes),
    PRIMARY KEY (release_mbid, original_id, mime, etag, total_size_bytes),
    FOREIGN KEY (release_mbid, original_id)
        REFERENCES public.cover_art_original_request_budget (release_mbid, original_id)
);

-- A C2.1 seed is evidence only. Existing charges carry no reliable streak.
INSERT INTO public.cover_art_original_request_progress
    (release_mbid, original_id, mime, etag, total_size_bytes, confirmed_prefix_bytes)
SELECT release_mbid, original_id, representation_mime, representation_etag,
    representation_total_bytes, confirmed_prefix_bytes
FROM public.cover_art_original_request_budget
WHERE representation_etag IS NOT NULL AND confirmed_prefix_bytes > 0;

-- C2.1 admitted numbered originals without necessarily creating the release
-- row. Give in-flight claims the same lock root that new numbered claims use.
INSERT INTO public.cover_art_archive_release (release_mbid)
SELECT DISTINCT release_mbid FROM public.cover_art_original_request_budget
WHERE original_id <> '' AND claim_expires_at > clock_timestamp()
ON CONFLICT (release_mbid) DO NOTHING;
