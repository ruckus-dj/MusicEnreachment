LOCK TABLE public.publication_reconciliation_request, public.scan_pipeline_publication_request IN ACCESS EXCLUSIVE MODE;

-- The legacy scheduler cannot recover pending generations without delivery
-- rows, and its scan reader cannot recover the new provenance ledger.
DO $rollback$
BEGIN
    IF EXISTS (SELECT 1 FROM public.scan_pipeline_publication_request) OR EXISTS (
        SELECT 1 FROM public.publication_reconciliation_request request
        JOIN public.publication_namespace_state ns ON ns.singleton AND ns.output_epoch=request.output_epoch
        WHERE request.requested_generation>request.reconciled_generation
          AND NOT EXISTS (
              SELECT 1 FROM public.publication_reconciliation_event event
              WHERE event.output_epoch=request.output_epoch AND event.position_id=request.position_id
                AND event.observed_generation=request.requested_generation AND event.state IN ('pending', 'dispatched')
          )
    ) THEN
        RAISE EXCEPTION 'cannot roll back pending publication updates while reconciliation work or scan provenance is retained';
    END IF;
END;
$rollback$;

DROP TRIGGER notify_pending_publication_update_after_attempt_delete ON public.track_publication_attempt;
DROP FUNCTION public.notify_pending_publication_update_after_attempt_delete();
DROP TABLE public.scan_pipeline_publication_request;
