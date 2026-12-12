LOCK TABLE public.publication_ordinary_install_permit IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.publication_ordinary_install_permit) THEN
        RAISE EXCEPTION 'cannot discard unresolved ordinary publication installations';
    END IF;
END;
$$;

DROP TRIGGER protect_ordinary_publication_install_current ON public.track_publication;
DROP FUNCTION public.protect_ordinary_publication_install_current();
DROP TRIGGER protect_ordinary_publication_install_member ON public.matching_local_recheck_publication;
DROP FUNCTION public.protect_ordinary_publication_install_member();
DROP TRIGGER protect_ordinary_publication_install_attempt ON public.track_publication_attempt;
DROP FUNCTION public.protect_ordinary_publication_install_attempt();
DROP TRIGGER protect_ordinary_publication_install_receipt ON public.publication_ordinary_install_permit;
DROP FUNCTION public.protect_ordinary_publication_install_receipt();
DROP TABLE public.publication_ordinary_install_permit;
