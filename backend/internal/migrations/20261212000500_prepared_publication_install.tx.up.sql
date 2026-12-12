CREATE TABLE public.publication_prepared_install_permit (
    token uuid PRIMARY KEY,
    operation_id uuid NOT NULL UNIQUE REFERENCES public.track_publication_attempt(operation_id),
    position_id uuid NOT NULL UNIQUE,
    epoch uuid NOT NULL,
    candidate_generation uuid NOT NULL,
    application_attempt integer NOT NULL CHECK (application_attempt > 0),
    river_job_id bigint NOT NULL CHECK (river_job_id > 0),
    river_attempt integer NOT NULL CHECK (river_attempt > 0),
    claim_uuid uuid NOT NULL,
    boot_uuid uuid NOT NULL,
    delivery_token text NOT NULL CHECK (delivery_token <> ''),
    native_authorized boolean NOT NULL,
    candidate_receipt jsonb NOT NULL,
    result_receipt jsonb NOT NULL
);

CREATE INDEX publication_prepared_install_permit_epoch_idx ON public.publication_prepared_install_permit(epoch);

-- A redelivered worker may advance the delivery phase but must retain the
-- exact attempt that authorized the native mutation.
CREATE FUNCTION public.protect_prepared_publication_install_attempt() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF (to_jsonb(OLD) - 'phase') IS DISTINCT FROM (to_jsonb(NEW) - 'phase')
       AND EXISTS (SELECT 1 FROM public.publication_prepared_install_permit WHERE operation_id=OLD.operation_id) THEN
        RAISE EXCEPTION 'prepared publication installation is unresolved' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER protect_prepared_publication_install_attempt
BEFORE UPDATE ON public.track_publication_attempt
FOR EACH ROW EXECUTE FUNCTION public.protect_prepared_publication_install_attempt();
