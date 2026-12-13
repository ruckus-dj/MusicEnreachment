DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.publication_prepared_install_permit WHERE automatic_recovery_rearmed)
       OR EXISTS (SELECT 1 FROM public.publication_ordinary_install_permit WHERE automatic_recovery_rearmed) THEN
        RAISE EXCEPTION 'cannot discard a consumed automatic native publication recovery budget';
    END IF;
END;
$$;

CREATE OR REPLACE FUNCTION public.protect_prepared_publication_install_receipt() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF to_jsonb(OLD) IS DISTINCT FROM to_jsonb(NEW) THEN
        RAISE EXCEPTION 'prepared publication installation receipt is immutable'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_prepared_install_pending';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.protect_ordinary_publication_install_receipt() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF (to_jsonb(OLD) - 'recovery_river_job_id') IS DISTINCT FROM (to_jsonb(NEW) - 'recovery_river_job_id') THEN
        RAISE EXCEPTION 'ordinary publication installation receipt is immutable'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_ordinary_install_pending';
    END IF;
    RETURN NEW;
END;
$$;

ALTER TABLE public.publication_ordinary_install_permit DROP COLUMN automatic_recovery_rearmed;
ALTER TABLE public.publication_prepared_install_permit DROP COLUMN automatic_recovery_rearmed;
