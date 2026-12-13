LOCK TABLE public.publication_ordinary_install_permit, public.publication_prepared_install_permit
    IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.publication_ordinary_install_permit)
        OR EXISTS (SELECT 1 FROM public.publication_prepared_install_permit) THEN
        RAISE EXCEPTION 'cannot discard unresolved publication installation endpoints';
    END IF;
END;
$$;

DROP TRIGGER protect_prepared_publication_install_current ON public.track_publication;
DROP FUNCTION public.protect_prepared_publication_install_current();
DROP TRIGGER protect_prepared_publication_install_receipt ON public.publication_prepared_install_permit;
DROP FUNCTION public.protect_prepared_publication_install_receipt();
DROP TRIGGER sync_prepared_publication_install_endpoints ON public.publication_prepared_install_permit;
DROP TRIGGER sync_ordinary_publication_install_endpoints ON public.publication_ordinary_install_permit;
DROP FUNCTION public.sync_publication_install_endpoints();
DROP TABLE public.publication_install_endpoint;
ALTER TABLE public.publication_prepared_install_permit DROP COLUMN install_scope;
ALTER TABLE public.publication_ordinary_install_permit DROP COLUMN install_scope;
