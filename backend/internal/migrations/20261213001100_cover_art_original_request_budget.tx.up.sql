-- Independent of River jobs, listings, and the lifetime of cached prefixes.
-- The empty original_id is the unresolved /front, never a numbered image.
CREATE TABLE public.cover_art_original_request_budget (
    release_mbid uuid NOT NULL CHECK (release_mbid <> '00000000-0000-0000-0000-000000000000'),
    original_id text NOT NULL CHECK (original_id = '' OR
        (original_id ~ '^[1-9][0-9]{0,19}$' AND
         (length(original_id) < 20 OR original_id COLLATE "C" <= '18446744073709551615'))),
    epoch bigint NOT NULL DEFAULT 1 CHECK (epoch > 0),
    request_count integer NOT NULL DEFAULT 0 CHECK (request_count BETWEEN 0 AND 30),
    claim_token uuid,
    claim_expires_at timestamptz,
    representation_mime text,
    representation_etag text,
    representation_total_bytes bigint,
    confirmed_prefix_bytes bigint NOT NULL DEFAULT 0 CHECK (confirmed_prefix_bytes >= 0),
    no_progress_streak integer NOT NULL DEFAULT 0 CHECK (no_progress_streak >= 0),
    retry_at timestamptz,
    reason text,
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'exhausted', 'succeeded')),
    PRIMARY KEY (release_mbid, original_id),
    CONSTRAINT cover_art_original_request_claim_shape CHECK (claim_expires_at IS NULL OR
        (claim_token IS NOT NULL AND claim_token <> '00000000-0000-0000-0000-000000000000'
         AND request_count > 0 AND state = 'pending')),
    CONSTRAINT cover_art_original_request_limit_shape CHECK
        (request_count < 30 OR claim_expires_at IS NOT NULL OR state <> 'pending'),
    CONSTRAINT cover_art_original_request_witness_shape CHECK (
        (representation_mime IS NULL AND representation_etag IS NULL AND
         representation_total_bytes IS NULL AND confirmed_prefix_bytes = 0)
        OR
        (original_id <> '' AND representation_mime IS NOT NULL
         AND representation_mime IN ('image/png', 'image/jpeg')
         AND representation_etag IS NOT NULL AND octet_length(representation_etag) BETWEEN 3 AND 252
         AND representation_etag COLLATE "C" ~ '^"[^"[:cntrl:] ]+"$'
         AND representation_total_bytes IS NOT NULL
         AND representation_total_bytes <= 67108864
         AND confirmed_prefix_bytes < representation_total_bytes))
);

-- A refund restores budget, not the token. Keep one narrow tombstone for
-- every committed claim, including refunds and lost acknowledgments. Pruning
-- any of them (including on epoch changes) would allow old callbacks to
-- settle a newly admitted claim with the same token.
CREATE TABLE public.cover_art_original_request_used_token (
    release_mbid uuid NOT NULL,
    original_id text NOT NULL,
    token uuid NOT NULL CHECK (token <> '00000000-0000-0000-0000-000000000000'),
    PRIMARY KEY (release_mbid, original_id, token),
    FOREIGN KEY (release_mbid, original_id)
        REFERENCES public.cover_art_original_request_budget (release_mbid, original_id)
);
