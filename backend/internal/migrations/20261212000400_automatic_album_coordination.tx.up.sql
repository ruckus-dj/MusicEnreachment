LOCK TABLE publication_automatic_album IN SHARE ROW EXCLUSIVE MODE;

ALTER TABLE publication_automatic_album ADD CONSTRAINT publication_automatic_album_delivery_key
    UNIQUE (apply_operation_id, album_delivery);

CREATE TABLE publication_automatic_album_cover_demand (
    apply_operation_id uuid NOT NULL,
    album_delivery uuid NOT NULL,
    position_id uuid NOT NULL,
    edition_id uuid NOT NULL,
    job_id bigint,
    exhausted boolean NOT NULL DEFAULT false,
    fallback boolean NOT NULL DEFAULT false,
    PRIMARY KEY (apply_operation_id, album_delivery),
    FOREIGN KEY (apply_operation_id, album_delivery)
        REFERENCES publication_automatic_album (apply_operation_id, album_delivery)
        ON UPDATE CASCADE ON DELETE CASCADE,
    CHECK (job_id IS NULL OR job_id > 0)
);

CREATE TABLE publication_automatic_album_lyrics_demand (
    apply_operation_id uuid NOT NULL,
    album_delivery uuid NOT NULL,
    position_id uuid NOT NULL,
    demanded boolean NOT NULL DEFAULT true,
    lookup_key text,
    job_id bigint,
    job_delivery uuid,
    exhausted boolean NOT NULL DEFAULT false,
    PRIMARY KEY (apply_operation_id, album_delivery, position_id),
    FOREIGN KEY (apply_operation_id, album_delivery)
        REFERENCES publication_automatic_album (apply_operation_id, album_delivery)
        ON UPDATE CASCADE ON DELETE CASCADE,
    CHECK (job_id IS NULL OR job_id > 0),
    CHECK ((job_id IS NULL) = (job_delivery IS NULL)),
    CHECK (lookup_key IS NOT NULL OR (job_id IS NULL AND NOT exhausted))
);

-- A legacy planner handoff can have no job ID, even while unfinished.
-- It is not a current position job and must not be repaired as one.
CREATE TABLE publication_automatic_album_legacy_position (
    apply_operation_id uuid NOT NULL,
    album_delivery uuid NOT NULL,
    position_id uuid NOT NULL,
    position_job_id bigint,
    done boolean NOT NULL DEFAULT false,
    failed boolean NOT NULL DEFAULT false,
    PRIMARY KEY (apply_operation_id, album_delivery, position_id),
    FOREIGN KEY (apply_operation_id, album_delivery)
        REFERENCES publication_automatic_album (apply_operation_id, album_delivery)
        ON UPDATE CASCADE ON DELETE CASCADE
);

CREATE INDEX publication_automatic_album_cover_demand_job_idx
    ON publication_automatic_album_cover_demand (job_id) WHERE NOT exhausted;
CREATE INDEX publication_automatic_album_lyrics_demand_job_idx
    ON publication_automatic_album_lyrics_demand (job_id) WHERE NOT exhausted;

-- The former cover writer stored the one album-wide demand in slot zero;
-- the demand's own position_id identifies the position that supplied it.
INSERT INTO publication_automatic_album_cover_demand
    (apply_operation_id, album_delivery, position_id, edition_id, job_id, exhausted, fallback)
SELECT album.apply_operation_id, album.album_delivery, (demand->>'position_id')::uuid,
    COALESCE((demand->>'edition_id')::uuid, '00000000-0000-0000-0000-000000000000'),
    NULLIF((demand->>'job_id')::bigint, 0), COALESCE((demand->>'exhausted')::boolean,false),
    COALESCE((demand->>'fallback')::boolean,false)
FROM publication_automatic_album album
CROSS JOIN LATERAL (SELECT album.scope->0->'first_cover_demand' AS demand) cover
WHERE jsonb_typeof(demand)='object';

INSERT INTO publication_automatic_album_lyrics_demand
    (apply_operation_id, album_delivery, position_id, demanded, lookup_key, job_id, job_delivery, exhausted)
SELECT album.apply_operation_id, album.album_delivery, (slot->>'position_id')::uuid,
    COALESCE((slot->>'first_lyrics_demand')::boolean,false), lookup->>'key', job_id,
    CASE WHEN job_id IS NOT NULL THEN album.album_delivery END,
    COALESCE((lookup->>'exhausted')::boolean,false)
FROM publication_automatic_album album
CROSS JOIN LATERAL jsonb_array_elements(album.scope) AS scope(slot)
CROSS JOIN LATERAL (SELECT slot->'first_lyrics_lookup' AS lookup) data
CROSS JOIN LATERAL (SELECT NULLIF((lookup->>'job_id')::bigint,0) AS job_id) owned
WHERE slot @> '{"first_lyrics_demand":true}'::jsonb OR jsonb_typeof(lookup)='object';

-- A lookup can outlive a dispatcher delivery rotation. Its registered River
-- payload records the original delivery. River runs after application
-- migrations on a fresh install, where no such lookups can exist yet.
DO $$
BEGIN
    IF to_regclass('river_job') IS NOT NULL THEN
        UPDATE publication_automatic_album_lyrics_demand demand
        SET job_delivery=(job.args->>'delivery')::uuid
        FROM river_job job
        WHERE job.id=demand.job_id AND job.kind='automatic_album_first_lyrics_v1'
            AND job.args->>'apply_operation_id'=demand.apply_operation_id::text
            AND job.args->>'position_id'=demand.position_id::text
            AND job.args->>'lookup_key'=demand.lookup_key
            AND pg_input_is_valid(job.args->>'delivery','uuid');
    END IF;
END
$$;

INSERT INTO publication_automatic_album_legacy_position
    (apply_operation_id, album_delivery, position_id, position_job_id, done, failed)
SELECT album.apply_operation_id, album.album_delivery, (slot->>'position_id')::uuid,
    NULLIF((slot->'prerequisites'->>'position_job_id')::bigint,0),
    COALESCE((slot->'prerequisites'->>'done')::boolean,false),
    COALESCE((slot->'prerequisites'->>'failed')::boolean,false)
FROM publication_automatic_album album
CROSS JOIN LATERAL jsonb_array_elements(album.scope) AS scope(slot)
WHERE jsonb_typeof(slot->'prerequisites')='object';

UPDATE publication_automatic_album album
SET scope = (
    SELECT jsonb_agg(slot - ARRAY['first_cover_demand','first_lyrics_demand','first_lyrics_lookup','prerequisites'] ORDER BY ordinal)
    FROM jsonb_array_elements(album.scope) WITH ORDINALITY AS scope(slot, ordinal)
)
WHERE EXISTS (
    SELECT 1 FROM jsonb_array_elements(album.scope) AS scope(slot)
    WHERE slot ?| ARRAY['first_cover_demand','first_lyrics_demand','first_lyrics_lookup','prerequisites']
);

ALTER TABLE publication_automatic_album ADD CONSTRAINT publication_automatic_album_scope_authorization_only
    CHECK (NOT jsonb_path_exists(scope, '$[*] ? (exists(@.first_cover_demand) || exists(@.first_lyrics_demand) || exists(@.first_lyrics_lookup) || exists(@.prerequisites))'));
