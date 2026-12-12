CREATE TABLE public.publication_ordinary_install_permit (
    token uuid PRIMARY KEY,
    operation_id uuid NOT NULL UNIQUE REFERENCES public.track_publication_attempt(operation_id),
    position_id uuid NOT NULL UNIQUE,
    epoch uuid NOT NULL,
    candidate_generation uuid NOT NULL,
    application_attempt integer NOT NULL CHECK (application_attempt > 0),
    river_job_id bigint NOT NULL CHECK (river_job_id > 0),
    river_attempt integer NOT NULL CHECK (river_attempt > 0),
    -- Set only when a verified-missing River job is replaced for inspection.
    -- The original delivery identity and native receipt remain immutable.
    recovery_river_job_id bigint CHECK (recovery_river_job_id > 0 AND recovery_river_job_id <> river_job_id),
    claim_uuid uuid NOT NULL,
    boot_uuid uuid NOT NULL,
    delivery_token text NOT NULL CHECK (delivery_token <> ''),
    relative_path text NOT NULL CHECK (relative_path <> ''),
    predecessor_position_id uuid,
    predecessor_relative_path text,
    CHECK ((predecessor_position_id IS NULL) = (predecessor_relative_path IS NULL)),
    receipt jsonb NOT NULL
);

CREATE UNIQUE INDEX publication_ordinary_install_target_idx ON public.publication_ordinary_install_permit(epoch, relative_path);
CREATE INDEX publication_ordinary_install_predecessor_idx ON public.publication_ordinary_install_permit(predecessor_position_id)
    WHERE predecessor_position_id IS NOT NULL;

CREATE FUNCTION public.protect_ordinary_publication_install_receipt() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF (to_jsonb(OLD) - 'recovery_river_job_id') IS DISTINCT FROM (to_jsonb(NEW) - 'recovery_river_job_id') THEN
        RAISE EXCEPTION 'ordinary publication installation receipt is immutable'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_ordinary_install_pending';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER protect_ordinary_publication_install_receipt
BEFORE UPDATE ON public.publication_ordinary_install_permit
FOR EACH ROW EXECUTE FUNCTION public.protect_ordinary_publication_install_receipt();

-- A redelivery can change phase, but it must recover the same attempt and
-- exact candidate. The permit FK also prevents removal of the attempt.
CREATE FUNCTION public.protect_ordinary_publication_install_attempt() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF (to_jsonb(OLD) - 'phase') IS DISTINCT FROM (to_jsonb(NEW) - 'phase')
       AND EXISTS (SELECT 1 FROM public.publication_ordinary_install_permit WHERE operation_id=OLD.operation_id) THEN
        RAISE EXCEPTION 'ordinary publication installation is unresolved'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_ordinary_install_pending';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER protect_ordinary_publication_install_attempt
BEFORE UPDATE ON public.track_publication_attempt
FOR EACH ROW EXECUTE FUNCTION public.protect_ordinary_publication_install_attempt();

CREATE FUNCTION public.protect_ordinary_publication_install_member() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.publication_ordinary_install_permit WHERE operation_id=OLD.operation_id) THEN
        RAISE EXCEPTION 'ordinary publication installation is unresolved'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_ordinary_install_pending';
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER protect_ordinary_publication_install_member
BEFORE UPDATE OR DELETE ON public.matching_local_recheck_publication
FOR EACH ROW EXECUTE FUNCTION public.protect_ordinary_publication_install_member();

-- A live permit protects the physical target and the CURRENT/predecessor
-- baseline, not desired metadata, selected assets or provider state.
CREATE FUNCTION public.protect_ordinary_publication_install_current() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND (OLD.position_id, OLD.epoch, OLD.generation, OLD.relative_path, OLD.ownership)
        IS NOT DISTINCT FROM (NEW.position_id, NEW.epoch, NEW.generation, NEW.relative_path, NEW.ownership) THEN
        RETURN NEW;
    END IF;
    IF EXISTS (SELECT 1 FROM public.publication_ordinary_install_permit p
        WHERE p.epoch=OLD.epoch AND (p.position_id=OLD.position_id OR p.predecessor_position_id=OLD.position_id
            OR p.relative_path=OLD.relative_path OR p.predecessor_relative_path=OLD.relative_path)) THEN
        RAISE EXCEPTION 'ordinary publication installation is unresolved'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_ordinary_install_pending';
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER protect_ordinary_publication_install_current
BEFORE UPDATE OR DELETE ON public.track_publication
FOR EACH ROW EXECUTE FUNCTION public.protect_ordinary_publication_install_current();
