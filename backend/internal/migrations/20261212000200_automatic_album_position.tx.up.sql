LOCK TABLE publication_automatic_album IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE publication_automatic_album_position (
    apply_operation_id uuid NOT NULL REFERENCES publication_automatic_album(apply_operation_id) ON DELETE CASCADE,
    position_id uuid NOT NULL,
    album_delivery uuid NOT NULL,
    position_job_id bigint,
    done boolean NOT NULL DEFAULT false,
    failed boolean NOT NULL DEFAULT false,
    PRIMARY KEY (apply_operation_id, position_id),
    CHECK (position_job_id IS NULL OR position_job_id > 0),
    CHECK (done OR position_job_id IS NOT NULL),
    CHECK (NOT failed OR done)
);

-- River may prune jobs before the child repair sweep can replace them.
-- Consequently position_job_id is intentionally not a foreign key.
CREATE UNIQUE INDEX publication_automatic_album_position_active_job_idx
    ON publication_automatic_album_position (position_job_id) WHERE NOT done;

INSERT INTO publication_automatic_album_position
    (apply_operation_id, position_id, album_delivery, position_job_id, done, failed)
SELECT album.apply_operation_id, (slot->>'position_id')::uuid, album.album_delivery,
    NULLIF((slot->'prerequisites'->>'position_job_id')::bigint, 0),
    COALESCE((slot->'prerequisites'->>'done')::boolean, false),
    COALESCE((slot->'prerequisites'->>'failed')::boolean, false)
FROM publication_automatic_album album
CROSS JOIN LATERAL jsonb_array_elements(album.scope) AS scope(slot)
WHERE slot @> '{"prerequisites":{"current_data":true}}'::jsonb;

UPDATE publication_automatic_album album
SET scope = (
    SELECT jsonb_agg(CASE WHEN slot @> '{"prerequisites":{"current_data":true}}'::jsonb
                     THEN slot - 'prerequisites' ELSE slot END ORDER BY ordinal)
    FROM jsonb_array_elements(album.scope) WITH ORDINALITY AS scope(slot, ordinal)
)
WHERE album.scope @> '[{"prerequisites":{"current_data":true}}]'::jsonb;
