-- Run inside the replay's read-only transaction. This is a review signal,
-- not a grouping rule or proof of a wrong release.
WITH members AS (
    SELECT DISTINCT l.source_root_id, regexp_replace(l.relative_path, '[^/]+$', '') AS folder,
           l.group_id, l.variant_id, v.observed_tags->'ALBUM' AS album,
           split_part(v.observed_tags#>>'{TRACK,0}', '/', 1) AS track,
           EXISTS (
               SELECT FROM matching_apply_receipt r
               WHERE r.group_id = l.group_id AND r.outcome = 'applied'
           ) AS applied
    FROM incoming_group_member_location l
    JOIN media_variant v ON v.id = l.variant_id
), split_albums AS (
    SELECT source_root_id, folder, album
    FROM members
    WHERE NOT applied AND btrim(album->>0) <> ''
    GROUP BY source_root_id, folder, album
    HAVING count(DISTINCT group_id) >= 2
), candidates AS (
    SELECT DISTINCT m.variant_id, m.track, a->>'position' AS assigned
    FROM members m
    JOIN split_albums USING (source_root_id, folder, album)
    LEFT JOIN incoming_match_evaluation e USING (group_id)
    LEFT JOIN LATERAL jsonb_array_elements(e.evaluation_evidence#>'{evaluation_decision,assignments}') a
        ON a->>'file_member_id' = m.variant_id::text
    WHERE m.applied
)
SELECT count(*) AS previously_applied,
       count(*) FILTER (WHERE track ~ '^[0-9]+$' AND assigned IS NOT NULL) AS comparable,
       count(*) FILTER (WHERE track ~ '^[0-9]+$' AND ltrim(track, '0') <> assigned) AS position_differs
FROM candidates;
