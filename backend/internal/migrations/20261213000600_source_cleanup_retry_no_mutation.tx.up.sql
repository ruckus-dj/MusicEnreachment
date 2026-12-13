-- An already retained start remains ambiguous. Only a new, definitive
-- no-op can record the terminal outcome distinct from completion.
ALTER TABLE public.source_cleanup_explicit_retry_resolution
    ADD COLUMN no_mutation_at timestamptz,
    ADD CONSTRAINT source_cleanup_retry_resolution_no_mutation_shape CHECK (
        no_mutation_at IS NULL OR (
            isfinite(no_mutation_at) AND no_mutation_at >= started_at
            AND completed_at IS NULL AND resolution_kind IS NULL
        )
    );

CREATE OR REPLACE FUNCTION public.compute_source_cleanup_frontier_transfer_proof(p_original_operation_id uuid, p_recovery_operation_id uuid) RETURNS jsonb
    LANGUAGE plpgsql
    AS $$
DECLARE
    grant_row public.source_cleanup_explicit_retry%ROWTYPE;
    recovery public.operation%ROWTYPE;
    returned_claim public.publication_execution_claim%ROWTYPE;
    original public.operation%ROWTYPE;
    original_claim uuid;
    incoming jsonb := '[]'::jsonb;
    resolutions jsonb := '[]'::jsonb;
    folded jsonb := '[]'::jsonb;
    item_row public.source_cleanup_item%ROWTYPE;
    current_item public.source_cleanup_recovery_item%ROWTYPE;
    resolution_row public.source_cleanup_explicit_retry_resolution%ROWTYPE;
    have_current boolean;
    found_resolution boolean;
    item_kind text;
    item_started timestamptz;
    item_completed timestamptz;
    compatible boolean;
    result jsonb;
BEGIN
    IF p_original_operation_id IS NULL OR p_recovery_operation_id IS NULL THEN
        RAISE EXCEPTION 'source cleanup frontier proof requires both operation identities' USING ERRCODE='23514';
    END IF;
    SELECT * INTO recovery FROM public.operation WHERE id=p_recovery_operation_id;
    IF NOT FOUND OR recovery.kind <> 'retry_publication_sources_v1' OR recovery.state <> 'failed'
       OR recovery.stage <> 'cleanup_retry_recovery_required' OR recovery.attempt <= 0 OR recovery.river_job_id IS NULL THEN
        RAISE EXCEPTION 'source cleanup frontier proof requires an exact failed recovery operation' USING ERRCODE='23514';
    END IF;
    IF recovery.input_snapshot->>'original_operation_id' IS DISTINCT FROM p_original_operation_id::text THEN
        RAISE EXCEPTION 'source cleanup recovery snapshot names another original operation' USING ERRCODE='23514';
    END IF;
    SELECT * INTO returned_claim FROM public.publication_execution_claim
    WHERE operation_id=recovery.id AND application_attempt=recovery.attempt AND river_job_id=recovery.river_job_id
      AND state='recovery_required';
    IF NOT FOUND OR (SELECT count(*) FROM public.publication_execution_claim WHERE operation_id=recovery.id)<>1
       OR returned_claim.river_attempt <= 0 OR returned_claim.claim_uuid IS NULL
       OR returned_claim.boot_uuid IS NULL OR returned_claim.delivery_token IS NULL OR returned_claim.delivery_token='' THEN
        RAISE EXCEPTION 'source cleanup frontier proof requires an exact returned recovery claim' USING ERRCODE='23514';
    END IF;
    SELECT * INTO original FROM public.operation WHERE id=p_original_operation_id;
    IF NOT FOUND OR original.kind <> 'cleanup_publication_sources_v1' OR original.state <> 'failed'
       OR original.stage <> 'cleanup_recovery_required' OR original.safe_error IS NULL OR original.safe_error=''
       OR original.finished_at IS NULL OR original.river_job_id IS NULL THEN
        RAISE EXCEPTION 'source cleanup frontier proof requires a failed original cleanup' USING ERRCODE='23514';
    END IF;
    SELECT claim_uuid INTO original_claim FROM public.publication_execution_claim
    WHERE operation_id=original.id AND application_attempt=original.attempt AND river_job_id=original.river_job_id
      AND state='recovery_required';
    IF original_claim IS NULL OR (SELECT count(*) FROM public.publication_execution_claim WHERE operation_id=original.id)<>1 THEN
        RAISE EXCEPTION 'source cleanup frontier proof requires the original execution claim' USING ERRCODE='23514';
    END IF;
    IF recovery.input_snapshot->>'original_claim_uuid' IS DISTINCT FROM original_claim::text THEN
        RAISE EXCEPTION 'source cleanup recovery snapshot names another original claim' USING ERRCODE='23514';
    END IF;
    SELECT * INTO grant_row FROM public.source_cleanup_explicit_retry
    WHERE original_operation_id=p_original_operation_id AND recovery_operation_id=p_recovery_operation_id
      AND consumed_application_attempt=returned_claim.application_attempt
      AND consumed_river_job_id=returned_claim.river_job_id AND consumed_claim_uuid=returned_claim.claim_uuid;
    IF NOT FOUND OR grant_row.original_claim_uuid <> original_claim
       OR grant_row.original_application_attempt<>original.attempt OR grant_row.original_river_job_id<>original.river_job_id
       OR grant_row.position_id::text IS DISTINCT FROM original.input_snapshot->>'position_id'
       OR grant_row.epoch::text IS DISTINCT FROM original.input_snapshot->>'output_epoch' THEN
        RAISE EXCEPTION 'source cleanup frontier proof requires the exact consumed grant' USING ERRCODE='23514';
    END IF;
    SELECT coalesce(jsonb_agg(to_jsonb(i) ORDER BY i.item_id),'[]'::jsonb) INTO incoming
    FROM public.source_cleanup_recovery_item i WHERE i.original_operation_id=p_original_operation_id;
    IF grant_row.frontier_revision IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM public.source_cleanup_recovery_state s WHERE s.original_operation_id=p_original_operation_id
          AND s.revision=grant_row.frontier_revision AND jsonb_typeof(s.proof->'folded_items')='array'
          AND s.proof->'folded_items'=incoming
    ) THEN
        RAISE EXCEPTION 'source cleanup grant pins a stale or mismatched frontier revision' USING ERRCODE='23514';
    END IF;
    IF grant_row.frontier_revision IS NULL AND EXISTS (
        SELECT 1 FROM public.source_cleanup_recovery_state WHERE original_operation_id=p_original_operation_id
    ) THEN
        RAISE EXCEPTION 'current source cleanup frontier cannot be transferred through an unpinned grant' USING ERRCODE='23514';
    END IF;
    IF jsonb_array_length(incoming)>0 AND (
        jsonb_array_length(incoming)<>(SELECT count(*) FROM public.source_cleanup_item WHERE operation_id=p_original_operation_id)
        OR EXISTS (SELECT 1 FROM public.source_cleanup_item i WHERE i.operation_id=p_original_operation_id
            AND NOT EXISTS (SELECT 1 FROM public.source_cleanup_recovery_item r
                WHERE r.original_operation_id=p_original_operation_id AND r.item_id=i.id))
    ) THEN
        RAISE EXCEPTION 'incoming source cleanup frontier does not exactly cover original items' USING ERRCODE='23514';
    END IF;
    -- Keep legacy proof JSON identical when there is no new evidence.
    SELECT coalesce(jsonb_agg(CASE WHEN r.no_mutation_at IS NULL THEN to_jsonb(r)-'no_mutation_at'
        ELSE to_jsonb(r) END ORDER BY r.item_id),'[]'::jsonb) INTO resolutions
    FROM public.source_cleanup_explicit_retry_resolution r
    WHERE r.retry_id=grant_row.id AND r.recovery_operation_id=p_recovery_operation_id
      AND r.application_attempt=returned_claim.application_attempt AND r.river_job_id=returned_claim.river_job_id
      AND r.claim_uuid=returned_claim.claim_uuid;

    FOR item_row IN SELECT * FROM public.source_cleanup_item WHERE operation_id=p_original_operation_id ORDER BY id LOOP
        SELECT * INTO current_item FROM public.source_cleanup_recovery_item
        WHERE original_operation_id=p_original_operation_id AND item_id=item_row.id;
        have_current := FOUND;
        IF have_current THEN
            item_kind := current_item.kind;
            item_started := current_item.started_at;
            item_completed := current_item.completed_at;
        ELSE
            item_kind := 'never_started';
            item_started := NULL;
            item_completed := NULL;
            IF item_row.mutation_claim_uuid=original_claim AND item_row.mutation_started_at IS NOT NULL THEN
                item_kind := 'uncertain';
                item_started := item_row.mutation_started_at;
                IF item_row.mutation_completed_at IS NOT NULL AND item_row.mutation_completed_at >= item_row.mutation_started_at THEN
                    item_kind := 'original_native_completed';
                    item_completed := item_row.mutation_completed_at;
                END IF;
            END IF;
        END IF;

        SELECT * INTO resolution_row FROM public.source_cleanup_explicit_retry_resolution
        WHERE retry_id=grant_row.id AND item_id=item_row.id AND recovery_operation_id=p_recovery_operation_id
          AND application_attempt=returned_claim.application_attempt AND river_job_id=returned_claim.river_job_id
          AND claim_uuid=returned_claim.claim_uuid;
        found_resolution := FOUND;
        IF found_resolution THEN
            IF resolution_row.no_mutation_at IS NOT NULL THEN
                -- A definitive no-op contributes no new mutation evidence.
                NULL;
            ELSIF resolution_row.completed_at IS NULL THEN
                IF item_kind NOT IN ('original_native_completed','native_removed','absent_after_explicit_retry') THEN
                    item_kind := 'uncertain';
                    item_started := resolution_row.started_at;
                    item_completed := NULL;
                END IF;
            ELSE
                compatible := (item_kind='original_native_completed' AND resolution_row.resolution_kind='original_native_completed')
                    OR (item_kind='native_removed' AND resolution_row.resolution_kind='native_removed')
                    OR (item_kind='absent_after_explicit_retry' AND resolution_row.resolution_kind='absent_after_explicit_retry')
                    OR (item_kind='uncertain' AND resolution_row.resolution_kind IN ('native_removed','absent_after_explicit_retry'))
                    OR (item_kind='never_started' AND resolution_row.resolution_kind='native_removed');
                IF NOT coalesce(compatible,false) THEN
                    RAISE EXCEPTION 'completed source cleanup resolution conflicts with incoming frontier' USING ERRCODE='23514';
                END IF;
                item_kind := resolution_row.resolution_kind;
                item_started := resolution_row.started_at;
                item_completed := resolution_row.completed_at;
            END IF;
        END IF;
        folded := folded || jsonb_build_array(jsonb_build_object(
            'original_operation_id',p_original_operation_id,'item_id',item_row.id,'kind',item_kind,
            'started_at',item_started,'completed_at',item_completed));
    END LOOP;
    IF jsonb_array_length(folded)=0 OR (jsonb_array_length(incoming)>0 AND jsonb_array_length(incoming)<>jsonb_array_length(folded)) THEN
        RAISE EXCEPTION 'source cleanup frontier proof has incomplete item coverage' USING ERRCODE='23514';
    END IF;
    result := jsonb_build_object(
        'version',1,'original_binding',grant_row.binding,'incoming_items',incoming,
        'latest_resolutions',resolutions,'folded_items',folded,
        'returned_recovery_operation_id',p_recovery_operation_id,
        'returned_application_attempt',returned_claim.application_attempt,
        'returned_river_job_id',returned_claim.river_job_id,
        'returned_river_attempt',returned_claim.river_attempt,
        'returned_claim_uuid',returned_claim.claim_uuid,
        'returned_boot_uuid',returned_claim.boot_uuid,
        'returned_delivery_token',returned_claim.delivery_token);
    RETURN result;
END $$;

CREATE OR REPLACE FUNCTION public.protect_source_cleanup_retry_resolution() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
        grant_row public.source_cleanup_explicit_retry%ROWTYPE;
        recovery_state public.source_cleanup_recovery_state%ROWTYPE;
        staged jsonb;
        folded_item jsonb;
        retry_state text;
BEGIN
    IF TG_OP='DELETE' THEN
        SELECT * INTO grant_row FROM public.source_cleanup_explicit_retry WHERE id=OLD.retry_id;
        SELECT * INTO recovery_state FROM public.source_cleanup_recovery_state WHERE original_operation_id=grant_row.original_operation_id;
        SELECT proof INTO staged FROM public.source_cleanup_frontier_transfer_proof
          WHERE transaction_id=txid_current() AND original_operation_id=grant_row.original_operation_id
            AND recovery_operation_id=grant_row.recovery_operation_id;
        IF FOUND AND grant_row.consumed_application_attempt=OLD.application_attempt
           AND grant_row.consumed_river_job_id=OLD.river_job_id AND grant_row.consumed_claim_uuid=OLD.claim_uuid
           AND staged IS NOT NULL AND staged->'original_binding'=grant_row.binding
           AND EXISTS (SELECT 1 FROM jsonb_array_elements(staged->'latest_resolutions') AS e(value)
                WHERE e.value=CASE WHEN OLD.no_mutation_at IS NULL THEN to_jsonb(OLD)-'no_mutation_at' ELSE to_jsonb(OLD) END) THEN
             SELECT e.value INTO folded_item FROM jsonb_array_elements(staged->'folded_items') AS e(value) WHERE e.value->>'item_id'=OLD.item_id::text;
            IF OLD.no_mutation_at IS NOT NULL THEN
                -- The canonical staged fold has already verified that this
                -- resolution preserved the incoming frontier.
                IF folded_item IS NOT NULL THEN RETURN OLD; END IF;
            ELSIF OLD.completed_at IS NULL THEN
                IF folded_item IS NOT NULL AND folded_item->>'kind' IN ('uncertain','native_removed','absent_after_explicit_retry','original_native_completed') THEN RETURN OLD; END IF;
            ELSIF OLD.resolution_kind='original_native_completed' AND folded_item->>'kind'='original_native_completed'
               OR OLD.resolution_kind='native_removed' AND folded_item->>'kind'='native_removed'
               OR OLD.resolution_kind='absent_after_explicit_retry' AND folded_item->>'kind'='absent_after_explicit_retry' THEN
                RETURN OLD;
             END IF;
        END IF;
        IF EXISTS (
            SELECT 1
            FROM public.source_cleanup_root_abandonment abandonment
            WHERE abandonment.original_operation_id=grant_row.original_operation_id
              AND abandonment.transaction_id=pg_current_xact_id()
              AND EXISTS (SELECT 1 FROM jsonb_array_elements(abandonment.evidence->'retry_resolutions') e(value)
                  WHERE e.value=to_jsonb(OLD))
              AND abandonment.evidence->'retry_grant'=to_jsonb(grant_row)
        ) THEN
            RETURN OLD;
        END IF;
        IF OLD.completed_at IS NULL OR OLD.resolution_kind IS NULL THEN
            RAISE EXCEPTION 'active source cleanup retry resolution start is immutable outside verified replacement' USING ERRCODE='23514';
        END IF;
        SELECT operation.state INTO retry_state
        FROM public.source_cleanup_explicit_retry retry_grant
        JOIN public.operation ON operation.id=retry_grant.recovery_operation_id WHERE retry_grant.id=OLD.retry_id;
        IF NOT FOUND OR retry_state IS NULL OR retry_state IN ('queued','running') THEN
            RAISE EXCEPTION 'source cleanup retry resolution owner is unavailable' USING ERRCODE='23514';
        END IF;
        RETURN OLD;
    END IF;
    IF ROW(NEW.retry_id, NEW.item_id, NEW.recovery_operation_id, NEW.application_attempt,
        NEW.river_job_id, NEW.claim_uuid, NEW.started_at)
       IS DISTINCT FROM ROW(OLD.retry_id, OLD.item_id, OLD.recovery_operation_id, OLD.application_attempt,
        OLD.river_job_id, OLD.claim_uuid, OLD.started_at) THEN
        RAISE EXCEPTION 'source cleanup retry resolution identity and start are immutable' USING ERRCODE='23514';
    END IF;
    IF OLD.completed_at IS NOT NULL OR OLD.resolution_kind IS NOT NULL OR OLD.no_mutation_at IS NOT NULL THEN
        RAISE EXCEPTION 'terminal source cleanup retry resolution is immutable' USING ERRCODE='23514';
    END IF;
    IF NEW.no_mutation_at IS NULL AND (NEW.completed_at IS NULL OR NEW.resolution_kind IS NULL) THEN
        RAISE EXCEPTION 'source cleanup retry resolution completion must be atomic' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $$;
