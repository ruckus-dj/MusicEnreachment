LOCK TABLE publication_automatic_album IN SHARE ROW EXCLUSIVE MODE;

ALTER TABLE publication_automatic_album DROP CONSTRAINT publication_automatic_album_scope_authorization_only;

UPDATE publication_automatic_album album
SET scope = COALESCE((
    SELECT jsonb_agg(slot
        || CASE WHEN cover.apply_operation_id IS NOT NULL THEN jsonb_build_object('first_cover_demand',
            jsonb_strip_nulls(jsonb_build_object('position_id',cover.position_id,'edition_id',cover.edition_id,
                'job_id',COALESCE(cover.job_id,0),'exhausted',NULLIF(cover.exhausted,false),'fallback',NULLIF(cover.fallback,false)))) ELSE '{}' END
        || CASE WHEN lyrics.demanded THEN '{"first_lyrics_demand":true}' ELSE '{}' END::jsonb
        || CASE WHEN lyrics.lookup_key IS NOT NULL THEN jsonb_build_object('first_lyrics_lookup',
            jsonb_strip_nulls(jsonb_build_object('key',lyrics.lookup_key,'job_id',COALESCE(lyrics.job_id,0),
                'exhausted',NULLIF(lyrics.exhausted,false)))) ELSE '{}' END
        || CASE WHEN legacy.apply_operation_id IS NOT NULL THEN jsonb_build_object('prerequisites',
            jsonb_strip_nulls(jsonb_build_object('position_job_id',legacy.position_job_id,'done',NULLIF(legacy.done,false),
                'failed',NULLIF(legacy.failed,false)))) ELSE '{}' END
        ORDER BY ordinal)
    FROM jsonb_array_elements(album.scope) WITH ORDINALITY AS scope(slot, ordinal)
    LEFT JOIN publication_automatic_album_cover_demand cover
        ON cover.apply_operation_id=album.apply_operation_id AND cover.album_delivery=album.album_delivery AND ordinal=1
    LEFT JOIN publication_automatic_album_lyrics_demand lyrics
        ON lyrics.apply_operation_id=album.apply_operation_id AND lyrics.album_delivery=album.album_delivery AND lyrics.position_id::text=slot->>'position_id'
    LEFT JOIN publication_automatic_album_legacy_position legacy
        ON legacy.apply_operation_id=album.apply_operation_id AND legacy.album_delivery=album.album_delivery AND legacy.position_id::text=slot->>'position_id'
), '[]'::jsonb);

DROP TABLE publication_automatic_album_legacy_position;
DROP TABLE publication_automatic_album_lyrics_demand;
DROP TABLE publication_automatic_album_cover_demand;
ALTER TABLE publication_automatic_album DROP CONSTRAINT publication_automatic_album_delivery_key;
