LOCK TABLE publication_automatic_album, publication_automatic_album_position IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM publication_automatic_album_position ledger
        JOIN publication_automatic_album album USING (apply_operation_id)
        WHERE (NOT ledger.done AND ledger.album_delivery <> album.album_delivery)
           OR (SELECT count(*) FROM jsonb_array_elements(album.scope) AS scope(slot)
               WHERE slot->>'position_id' = ledger.position_id::text) <> 1
           OR EXISTS (SELECT 1 FROM jsonb_array_elements(album.scope) AS scope(slot)
                      WHERE slot->>'position_id' = ledger.position_id::text AND slot ? 'prerequisites')
    ) THEN
        RAISE EXCEPTION 'cannot roll back automatic album positions without discarding retained delivery authority';
    END IF;
END
$$;

UPDATE publication_automatic_album album
SET scope = (
    SELECT jsonb_agg(CASE WHEN ledger.position_id IS NULL THEN slot
                     ELSE jsonb_set(slot, '{prerequisites}', jsonb_strip_nulls(jsonb_build_object(
                         'current_data', true, 'position_job_id', ledger.position_job_id,
                         'done', NULLIF(ledger.done, false), 'failed', NULLIF(ledger.failed, false)
                     ))) END ORDER BY ordinal)
    FROM jsonb_array_elements(album.scope) WITH ORDINALITY AS scope(slot, ordinal)
    LEFT JOIN publication_automatic_album_position ledger ON ledger.apply_operation_id = album.apply_operation_id
        AND ledger.position_id::text = slot->>'position_id'
)
WHERE EXISTS (SELECT 1 FROM publication_automatic_album_position ledger
              WHERE ledger.apply_operation_id = album.apply_operation_id);

DROP TABLE publication_automatic_album_position;
