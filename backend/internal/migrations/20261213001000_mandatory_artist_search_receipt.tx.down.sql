DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.matching_provider_dependency
        WHERE terminal_outcome IS DISTINCT FROM 'succeeded' AND accepted_artist_response->'search_delivery' IS NOT NULL
    ) THEN
        RAISE EXCEPTION 'cannot discard pending mandatory artist search receipt authority';
    END IF;
END;
$$;

CREATE OR REPLACE FUNCTION public.guard_matching_artist_response() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.accepted_artist_response IS NOT NULL AND (
        NEW.accepted_artist_response IS DISTINCT FROM OLD.accepted_artist_response
        OR NEW.parent_run_id IS DISTINCT FROM OLD.parent_run_id
        OR NEW.request_id IS DISTINCT FROM OLD.request_id
    ) THEN
        RAISE EXCEPTION 'accepted artist matching response is immutable';
    END IF;
    RETURN NEW;
END;
$$;
