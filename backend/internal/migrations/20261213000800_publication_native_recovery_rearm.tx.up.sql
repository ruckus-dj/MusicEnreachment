-- River can cancel a rearmed job before it acquires a new attempt number.
-- Keep the one automatic inspection budget with the exact native permit.
ALTER TABLE public.publication_prepared_install_permit
    ADD COLUMN automatic_recovery_rearmed boolean NOT NULL DEFAULT false;
ALTER TABLE public.publication_ordinary_install_permit
    ADD COLUMN automatic_recovery_rearmed boolean NOT NULL DEFAULT false;

CREATE OR REPLACE FUNCTION public.protect_prepared_publication_install_receipt() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF (to_jsonb(OLD) - 'automatic_recovery_rearmed') IS DISTINCT FROM (to_jsonb(NEW) - 'automatic_recovery_rearmed')
       OR (OLD.automatic_recovery_rearmed AND NOT NEW.automatic_recovery_rearmed) THEN
        RAISE EXCEPTION 'prepared publication installation receipt is immutable'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_prepared_install_pending';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.protect_ordinary_publication_install_receipt() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF (to_jsonb(OLD) - 'recovery_river_job_id' - 'automatic_recovery_rearmed')
       IS DISTINCT FROM (to_jsonb(NEW) - 'recovery_river_job_id' - 'automatic_recovery_rearmed')
       OR (OLD.automatic_recovery_rearmed AND NOT NEW.automatic_recovery_rearmed) THEN
        RAISE EXCEPTION 'ordinary publication installation receipt is immutable'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_ordinary_install_pending';
    END IF;
    RETURN NEW;
END;
$$;
