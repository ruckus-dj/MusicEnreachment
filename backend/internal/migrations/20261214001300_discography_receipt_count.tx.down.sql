-- Replay authority stays on the matching dependency, not this counter.
ALTER TABLE public.provider_artist_discography DROP COLUMN receipt_capture_count;
