LOCK TABLE public.publication_workspace IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.publication_workspace) THEN
        RAISE EXCEPTION 'cannot discard live publication workspace registrations';
    END IF;
END;
$$;

DROP TABLE public.publication_workspace;
