LOCK TABLE public.publication_ordinary_install_permit, public.publication_prepared_install_permit
    IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.publication_ordinary_install_permit)
        OR EXISTS (SELECT 1 FROM public.publication_prepared_install_permit) THEN
        RAISE EXCEPTION 'cannot migrate unresolved publication installations';
    END IF;
END;
$$;

ALTER TABLE public.publication_ordinary_install_permit ADD COLUMN install_scope jsonb NOT NULL;
ALTER TABLE public.publication_prepared_install_permit ADD COLUMN install_scope jsonb NOT NULL;

-- A single set of endpoint claims guards both otherwise independent permit
-- lifecycles. Uniqueness also checks newer rows under repeatable read.
CREATE TABLE public.publication_install_endpoint (
    epoch uuid NOT NULL,
    operation_id uuid NOT NULL,
    permit_kind text NOT NULL CHECK (permit_kind IN ('ordinary', 'prepared')),
    endpoint_kind text NOT NULL CHECK (endpoint_kind IN ('position', 'canonical', 'path')),
    endpoint_value text NOT NULL CHECK (endpoint_value <> ''),
    endpoint_digest bytea NOT NULL
);

-- Bound the index entry size even for long paths; a hash collision fails
-- admission closed. Conflict probes compare the full original endpoint.
CREATE UNIQUE INDEX publication_install_endpoint_unique
    ON public.publication_install_endpoint(epoch, endpoint_kind, endpoint_digest);
CREATE INDEX publication_install_endpoint_operation_idx
    ON public.publication_install_endpoint(operation_id, permit_kind);

CREATE FUNCTION public.sync_publication_install_endpoints() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        DELETE FROM public.publication_install_endpoint
            WHERE operation_id=OLD.operation_id AND permit_kind=TG_ARGV[0];
        RETURN OLD;
    END IF;

    INSERT INTO public.publication_install_endpoint(epoch, operation_id, permit_kind, endpoint_kind, endpoint_value, endpoint_digest)
    SELECT NEW.epoch, NEW.operation_id, TG_ARGV[0], e.kind, e.value, sha256(convert_to(e.value, 'UTF8'))
    FROM (
        VALUES ('position', NEW.position_id::text),
               ('position', NEW.install_scope #>> '{Predecessor,PositionID}'),
               ('canonical', NEW.install_scope #>> '{Target,CanonicalKey}'),
               ('canonical', NEW.install_scope #>> '{Predecessor,CanonicalKey}'),
               ('path', NEW.install_scope #>> '{Target,RelativePath}'),
               ('path', NEW.install_scope #>> '{Predecessor,RelativePath}')
    ) AS e(kind, value)
    WHERE e.value IS NOT NULL
    GROUP BY e.kind, e.value
    ORDER BY e.kind, sha256(convert_to(e.value, 'UTF8')), e.value;
    RETURN NEW;
END;
$$;

CREATE TRIGGER sync_ordinary_publication_install_endpoints
AFTER INSERT OR DELETE ON public.publication_ordinary_install_permit
FOR EACH ROW EXECUTE FUNCTION public.sync_publication_install_endpoints('ordinary');

CREATE TRIGGER sync_prepared_publication_install_endpoints
AFTER INSERT OR DELETE ON public.publication_prepared_install_permit
FOR EACH ROW EXECUTE FUNCTION public.sync_publication_install_endpoints('prepared');

CREATE FUNCTION public.protect_prepared_publication_install_receipt() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF to_jsonb(OLD) IS DISTINCT FROM to_jsonb(NEW) THEN
        RAISE EXCEPTION 'prepared publication installation receipt is immutable'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_prepared_install_pending';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER protect_prepared_publication_install_receipt
BEFORE UPDATE ON public.publication_prepared_install_permit
FOR EACH ROW EXECUTE FUNCTION public.protect_prepared_publication_install_receipt();

CREATE FUNCTION public.protect_prepared_publication_install_current() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND (OLD.position_id, OLD.epoch, OLD.generation, OLD.relative_path, OLD.ownership)
        IS NOT DISTINCT FROM (NEW.position_id, NEW.epoch, NEW.generation, NEW.relative_path, NEW.ownership) THEN
        RETURN NEW;
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.publication_install_endpoint
        WHERE epoch=OLD.epoch AND permit_kind='prepared' AND (
            (endpoint_kind='position' AND endpoint_value=OLD.position_id::text)
            OR (endpoint_kind='path' AND endpoint_value=OLD.relative_path))
    ) THEN
        RAISE EXCEPTION 'prepared publication installation is unresolved'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_prepared_install_pending';
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER protect_prepared_publication_install_current
BEFORE UPDATE OR DELETE ON public.track_publication
FOR EACH ROW EXECUTE FUNCTION public.protect_prepared_publication_install_current();
