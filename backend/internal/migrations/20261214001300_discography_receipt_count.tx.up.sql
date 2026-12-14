-- Counts first matching captures committed against this shared discography
-- snapshot row across refreshes. It is neither the content revision nor the
-- replay cursor, and it is never replayed itself.
ALTER TABLE public.provider_artist_discography
    ADD COLUMN receipt_capture_count bigint NOT NULL DEFAULT 0 CHECK (receipt_capture_count >= 0);
