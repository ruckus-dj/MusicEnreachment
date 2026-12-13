CREATE OR REPLACE FUNCTION public.guard_matching_artist_response() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    child_attempt integer;
    child_state text;
    delivery jsonb;
BEGIN
    IF OLD.accepted_artist_response IS NULL THEN
        RETURN NEW;
    END IF;
    IF NEW.parent_run_id IS NOT DISTINCT FROM OLD.parent_run_id
        AND NEW.request_id IS NOT DISTINCT FROM OLD.request_id
        AND NEW.accepted_artist_response IS NOT DISTINCT FROM OLD.accepted_artist_response THEN
        RETURN NEW;
    END IF;

    -- Only the frozen owner of a mandatory search can retire old evidence.
    -- Other artist responses and settled successes stay immutable.
    IF NEW.parent_run_id = OLD.parent_run_id AND NEW.request_id = OLD.request_id
        AND NEW.cache_key = OLD.cache_key AND NEW.terminal_outcome IS NULL THEN
        SELECT child.attempt, child.state INTO child_attempt, child_state
        FROM public.operation child
        JOIN public.matching_acquisition acquisition ON acquisition.run_id=OLD.parent_run_id
        WHERE child.id=OLD.request_id AND child.mandatory_artist_search
            AND acquisition.intent->'initial_provider_inputs'->0->>'operation_id'=child.id::text;
        IF FOUND THEN
            delivery := jsonb_build_object('operation_id', OLD.request_id, 'attempt', child_attempt);
            IF OLD.accepted_artist_response->'search_delivery' IS DISTINCT FROM delivery AND (
                (OLD.terminal_outcome='failed' AND child_state='queued' AND NEW.accepted_artist_response IS NULL)
                OR (OLD.terminal_outcome IS NULL AND child_state='running'
                    AND NEW.accepted_artist_response->'search_delivery'=delivery)
            ) THEN
                RETURN NEW;
            END IF;
        END IF;
    END IF;
    RAISE EXCEPTION 'accepted artist matching response is immutable';
END;
$$;
