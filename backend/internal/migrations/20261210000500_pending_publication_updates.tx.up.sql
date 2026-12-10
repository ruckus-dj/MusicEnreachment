-- Scan provenance is independent of both River deliveries and request row
-- retention. Generation bounds keep unrelated later requests out of a scan.
-- A read hold is durable native-command safety authority, not a River claim.
-- An operator must establish quiescence through the old recovery path first.
LOCK TABLE public.operation_tool_read_hold IN SHARE ROW EXCLUSIVE MODE;
DO $check_quiescence$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.operation_tool_read_hold hold
        JOIN public.operation op ON op.id=hold.operation_id
        WHERE op.kind='publication_reconcile_v1'
    ) THEN
        RAISE EXCEPTION 'cannot retire publication reconciliation: a tool read hold is retained; establish native-command quiescence before upgrading';
    END IF;
END;
$check_quiescence$;

CREATE TABLE public.scan_pipeline_publication_request (
    parent_operation_id uuid NOT NULL,
    output_epoch uuid NOT NULL,
    position_id uuid NOT NULL,
    generation bigint NOT NULL CHECK (generation > 0),
    settled_at timestamptz,
    manual boolean NOT NULL DEFAULT false CHECK (NOT manual OR settled_at IS NOT NULL),
    PRIMARY KEY (parent_operation_id, output_epoch, position_id, generation)
);

CREATE INDEX scan_pipeline_publication_request_pending
    ON public.scan_pipeline_publication_request (output_epoch, position_id, generation)
    WHERE settled_at IS NULL;

-- Keep the existing inbound edges. A retired operation remains the parent of
-- its replacement obligation, including when several scans share an event.
INSERT INTO public.scan_pipeline_publication_request (parent_operation_id, output_epoch, position_id, generation)
SELECT event.operation_id, event.output_epoch, event.position_id, request.requested_generation
FROM public.publication_reconciliation_event event
JOIN public.operation op ON op.id=event.operation_id
JOIN public.publication_reconciliation_request request USING (output_epoch, position_id)
JOIN public.publication_namespace_state ns ON ns.singleton AND ns.output_epoch=event.output_epoch
WHERE request.requested_generation>request.reconciled_generation
  AND EXISTS (
      SELECT 1 FROM public.scan_pipeline_publication edge WHERE edge.operation_id=op.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM public.scan_pipeline_operation_end ending WHERE ending.operation_id=op.id
  )
  AND (
      event.state IN ('pending', 'dispatched')
      OR (
          event.state='completed' AND op.state='failed' AND op.stage='waiting'
          AND op.safe_error='publication attempt is retained'
          AND NOT EXISTS (
              SELECT 1 FROM public.scan_pipeline_publication edge WHERE edge.parent_operation_id=op.id
          )
      )
  );

-- River owns its schema and may not have bootstrapped yet on a fresh install.
-- Retire even orphaned legacy deliveries; the dirty scopes remain intact.
DO $retire_jobs$
BEGIN
    IF to_regclass('public.river_job') IS NOT NULL THEN
        IF EXISTS (
            SELECT 1 FROM public.river_job
            WHERE kind='publication_reconcile_v1' AND state IN ('available', 'pending', 'retryable', 'scheduled', 'running')
        ) THEN
            UPDATE public.river_job SET state='cancelled', finalized_at=now()
            WHERE kind='publication_reconcile_v1' AND state IN ('available', 'pending', 'retryable', 'scheduled', 'running');
        END IF;
    END IF;
END;
$retire_jobs$;

UPDATE public.operation
SET state=CASE WHEN state IN ('queued', 'running') THEN 'failed' ELSE state END,
    stage=CASE WHEN state IN ('queued', 'running') THEN 'retired' ELSE stage END,
    safe_error=CASE WHEN state IN ('queued', 'running') THEN 'publication reconciliation delivery retired; pending updates retained' ELSE safe_error END,
    finished_at=COALESCE(finished_at, now()), updated_at=now(), tools_read_required=false
WHERE kind='publication_reconcile_v1' AND (state IN ('queued', 'running') OR tools_read_required);

-- Terminal history is retained. Active delivery rows no longer authorize
-- anything and would otherwise block deletion even after their scopes settle.
DELETE FROM public.publication_reconciliation_event WHERE state IN ('pending', 'dispatched');

CREATE FUNCTION public.notify_pending_publication_update_after_attempt_delete() RETURNS trigger
    LANGUAGE plpgsql SET search_path = pg_catalog, public
AS $notify$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.publication_reconciliation_request request
        JOIN public.publication_namespace_state ns ON ns.singleton AND ns.output_epoch=request.output_epoch
        JOIN public.publication_reconciliation_dirty_scope scope
          ON scope.output_epoch=request.output_epoch AND scope.position_id=request.position_id
        WHERE request.output_epoch=OLD.epoch AND request.position_id=OLD.position_id
          AND request.requested_generation>request.reconciled_generation
    ) THEN
        PERFORM pg_notify('publication_reconciliation_wake', OLD.epoch::text || ':' || OLD.position_id::text);
    END IF;
    RETURN OLD;
END;
$notify$;

CREATE TRIGGER notify_pending_publication_update_after_attempt_delete
    AFTER DELETE ON public.track_publication_attempt FOR EACH ROW
    EXECUTE FUNCTION public.notify_pending_publication_update_after_attempt_delete();
