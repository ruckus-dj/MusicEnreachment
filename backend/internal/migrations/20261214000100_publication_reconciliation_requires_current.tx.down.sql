LOCK TABLE public.publication_reconciliation_request, public.publication_reconciliation_dirty_scope
    IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM public.publication_reconciliation_request r
        WHERE r.requires_current
          AND (r.requested_generation > r.reconciled_generation
            OR EXISTS (
                SELECT 1
                FROM public.publication_reconciliation_dirty_scope s
                WHERE s.output_epoch = r.output_epoch AND s.position_id = r.position_id
            ))
    ) THEN
        RAISE EXCEPTION 'cannot discard pending publication reconciliation that requires a current publication';
    END IF;
END;
$$;

ALTER TABLE public.publication_reconciliation_request
    DROP COLUMN requires_current;
