-- Refuse rollback if any retained release lookup registration needs this kind.
ALTER TABLE public.matching_fallback_request_registration
    DROP CONSTRAINT matching_fallback_request_registration_kind_check,
    ADD CONSTRAINT matching_fallback_request_registration_kind_check
        CHECK (kind IN ('provider_release_search', 'provider_recording_search'));
