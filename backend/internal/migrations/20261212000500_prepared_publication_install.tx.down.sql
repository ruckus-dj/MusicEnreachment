LOCK TABLE public.publication_prepared_install_permit IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.publication_prepared_install_permit) THEN
        RAISE EXCEPTION 'cannot discard unresolved prepared publication installations';
    END IF;
END;
$$;

DROP TRIGGER protect_prepared_publication_install_attempt ON public.track_publication_attempt;
DROP FUNCTION public.protect_prepared_publication_install_attempt();
DROP TABLE public.publication_prepared_install_permit;
