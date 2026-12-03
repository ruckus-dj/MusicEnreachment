LOCK TABLE public.publication_attempt_cover_input, public.publication_cover_derivative IN ACCESS EXCLUSIVE MODE;
--bun:split
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.publication_attempt_cover_input
        WHERE cover_transform_version IS NOT NULL
    ) THEN
        RAISE EXCEPTION 'refusing to drop publication cover derivative authority referenced by a publication attempt';
    END IF;
END $$;
--bun:split
ALTER TABLE public.publication_attempt_cover_input
    DROP CONSTRAINT publication_attempt_cover_input_cover_derivative_fkey,
    DROP CONSTRAINT publication_attempt_cover_input_version_check,
    DROP COLUMN cover_transform_version;
--bun:split
DROP TRIGGER publication_cover_derivative_immutable ON public.publication_cover_derivative;
--bun:split
DROP FUNCTION public.reject_publication_cover_derivative_mutation();
--bun:split
DROP TABLE public.publication_cover_derivative;
