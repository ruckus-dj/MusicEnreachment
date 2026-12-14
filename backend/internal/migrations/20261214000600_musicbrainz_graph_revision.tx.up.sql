-- Unwritten keys have revision zero. The guard outlives registry rows, bindings
-- and aliases so that a key cannot return to zero when its graph is removed.
CREATE TABLE public.musicbrainz_graph_revision (
    provider_id uuid NOT NULL,
    entity_kind text NOT NULL CHECK (entity_kind IN ('artist', 'release', 'recording')),
    provider_key text NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    last_writer xid8 NOT NULL,
    base_revision bigint NOT NULL CHECK (base_revision >= 0),
    PRIMARY KEY (provider_id, entity_kind, provider_key)
);

CREATE FUNCTION public.advance_musicbrainz_graph_revision(
    provider_id uuid, entity_kind text, provider_key text, observed bigint
) RETURNS void
LANGUAGE plpgsql VOLATILE
AS $$
DECLARE
    affected integer;
    current_xid xid8 := pg_current_xact_id();
BEGIN
    IF observed = 0 THEN
        INSERT INTO public.musicbrainz_graph_revision
            (provider_id, entity_kind, provider_key, revision, last_writer, base_revision)
        VALUES ($1, $2, $3, nextval('public.catalog_edge_revision_seq'), current_xid, 0)
        ON CONFLICT ON CONSTRAINT musicbrainz_graph_revision_pkey DO NOTHING;
        GET DIAGNOSTICS affected = ROW_COUNT;
        IF affected = 1 THEN
            RETURN;
        END IF;
    END IF;

    -- A conflict against an absent key is only safe if we wrote it ourselves.
    -- Preserve the version before the first change in this transaction.
    UPDATE public.musicbrainz_graph_revision AS r
    SET revision = nextval('public.catalog_edge_revision_seq'),
        base_revision = CASE WHEN r.last_writer = current_xid THEN r.base_revision ELSE r.revision END,
        last_writer = current_xid
    WHERE (r.provider_id, r.entity_kind, r.provider_key) = ($1, $2, $3)
      AND (r.revision = observed OR r.last_writer = current_xid);
    GET DIAGNOSTICS affected = ROW_COUNT;
    IF affected <> 1 THEN
        RAISE EXCEPTION 'MusicBrainz graph revision for %/%/% is missing or stale', $1, $2, $3
            USING ERRCODE = '40001';
    END IF;
END;
$$;

-- Manual entity receipts name a registry row, not an MBID. Without a registry
-- row that receipt has no graph key; a later registration advances its key.
CREATE FUNCTION public.musicbrainz_graph_registry_key(identity_provider uuid, kind text, entity_id uuid)
RETURNS text
LANGUAGE sql STABLE
AS $$
    SELECT binding_provider_key FROM public.provider_artist
    WHERE kind = 'artist' AND (provider_id, id) = (identity_provider, entity_id)
    UNION ALL
    SELECT binding_provider_key FROM public.provider_recording
    WHERE kind = 'recording' AND (provider_id, id) = (identity_provider, entity_id);
$$;

-- Read revisions from the outer statement's snapshot, even after a wait in
-- the original write or its FK checks. Only the conditional DML is VOLATILE.
CREATE FUNCTION public.advance_musicbrainz_graph_revisions() RETURNS trigger
LANGUAGE plpgsql STABLE
AS $$
DECLARE
    old_provider uuid;
    new_provider uuid;
    old_kind text := TG_ARGV[0];
    new_kind text := TG_ARGV[0];
    old_key text;
    new_key text;
    old_target text;
    new_target text;
    guard record;
BEGIN
    IF TG_OP <> 'INSERT' THEN old_provider := OLD.provider_id; END IF;
    IF TG_OP <> 'DELETE' THEN new_provider := NEW.provider_id; END IF;

    CASE TG_TABLE_NAME
        WHEN 'musicbrainz_accepted_alias' THEN
            IF TG_OP = 'UPDATE' AND
               (OLD.provider_id, OLD.entity_kind, OLD.old_mbid, OLD.target_mbid) IS NOT DISTINCT FROM
               (NEW.provider_id, NEW.entity_kind, NEW.old_mbid, NEW.target_mbid) THEN
                RETURN NULL;
            END IF;
            IF TG_OP <> 'INSERT' THEN
                old_kind := OLD.entity_kind;
                old_key := OLD.old_provider_key;
                old_target := OLD.target_provider_key;
            END IF;
            IF TG_OP <> 'DELETE' THEN
                new_kind := NEW.entity_kind;
                new_key := NEW.old_provider_key;
                new_target := NEW.target_provider_key;
            END IF;
        WHEN 'provider_local_artist' THEN
            -- A registry rekey can cascade only the eligibility witness. The
            -- registry trigger already covers that, not a change of owner.
            IF TG_OP = 'UPDATE' AND
               (OLD.provider_id, OLD.provider_artist_id, OLD.local_artist_id) IS NOT DISTINCT FROM
               (NEW.provider_id, NEW.provider_artist_id, NEW.local_artist_id) THEN
                RETURN NULL;
            END IF;
            IF TG_OP <> 'INSERT' THEN old_key := OLD.binding_provider_key; END IF;
            IF TG_OP <> 'DELETE' THEN new_key := NEW.binding_provider_key; END IF;
        WHEN 'musicbrainz_manual_entity_receipt' THEN
            IF TG_OP = 'UPDATE' AND
               (OLD.provider_id, OLD.entity_kind, OLD.old_provider_entity_id) IS NOT DISTINCT FROM
               (NEW.provider_id, NEW.entity_kind, NEW.old_provider_entity_id) THEN
                RETURN NULL;
            END IF;
            IF TG_OP <> 'INSERT' THEN
                old_kind := OLD.entity_kind;
                old_key := public.musicbrainz_graph_registry_key(old_provider, old_kind, OLD.old_provider_entity_id);
            END IF;
            IF TG_OP <> 'DELETE' THEN
                new_kind := NEW.entity_kind;
                new_key := public.musicbrainz_graph_registry_key(new_provider, new_kind, NEW.old_provider_entity_id);
            END IF;
        WHEN 'musicbrainz_manual_release_receipt' THEN
            IF TG_OP = 'UPDATE' AND
               (OLD.provider_id, OLD.retired_mbid) IS NOT DISTINCT FROM (NEW.provider_id, NEW.retired_mbid) THEN
                RETURN NULL;
            END IF;
            IF TG_OP <> 'INSERT' THEN old_key := OLD.retired_mbid::text; END IF;
            IF TG_OP <> 'DELETE' THEN new_key := NEW.retired_mbid::text; END IF;
        ELSE
            -- Registry identity includes the row ID and exact lookup key, even
            -- if the old and new values normalize to the same guard key.
            IF TG_OP = 'UPDATE' AND
               (OLD.provider_id, OLD.id, OLD.provider_key) IS NOT DISTINCT FROM
               (NEW.provider_id, NEW.id, NEW.provider_key) THEN
                RETURN NULL;
            END IF;
            IF TG_OP <> 'INSERT' THEN old_key := OLD.binding_provider_key; END IF;
            IF TG_OP <> 'DELETE' THEN new_key := NEW.binding_provider_key; END IF;
    END CASE;

    FOR guard IN
        SELECT keys.provider_id, keys.entity_kind, keys.provider_key, COALESCE(r.revision, 0) AS revision
        FROM (
            SELECT DISTINCT provider_id, entity_kind, provider_key
            FROM (VALUES (old_provider, old_kind, old_key), (old_provider, old_kind, old_target),
                         (new_provider, new_kind, new_key), (new_provider, new_kind, new_target))
                AS candidates(provider_id, entity_kind, provider_key)
            WHERE provider_key IS NOT NULL
        ) keys
        LEFT JOIN public.musicbrainz_graph_revision r USING (provider_id, entity_kind, provider_key)
        ORDER BY keys.provider_id, keys.entity_kind, keys.provider_key
    LOOP
        PERFORM public.advance_musicbrainz_graph_revision(
            guard.provider_id, guard.entity_kind, guard.provider_key, guard.revision);
    END LOOP;
    RETURN NULL;
END;
$$;

CREATE TRIGGER advance_musicbrainz_graph_revisions
AFTER INSERT OR UPDATE OF id, provider_id, provider_key OR DELETE ON public.provider_artist
FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions('artist');

CREATE TRIGGER advance_musicbrainz_graph_revisions
AFTER INSERT OR UPDATE OF id, provider_id, provider_key OR DELETE ON public.provider_release
FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions('release');

CREATE TRIGGER advance_musicbrainz_graph_revisions
AFTER INSERT OR UPDATE OF id, provider_id, provider_key OR DELETE ON public.provider_recording
FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions('recording');

CREATE TRIGGER advance_musicbrainz_graph_revisions
AFTER INSERT OR UPDATE OF provider_id, provider_artist_id, local_artist_id OR DELETE ON public.provider_local_artist
FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions('artist');

CREATE TRIGGER advance_musicbrainz_graph_revisions
AFTER INSERT OR UPDATE OF provider_id, entity_kind, old_mbid, target_mbid OR DELETE ON public.musicbrainz_accepted_alias
FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions();

CREATE TRIGGER advance_musicbrainz_graph_revisions
AFTER INSERT OR UPDATE OF provider_id, entity_kind, old_provider_entity_id OR DELETE ON public.musicbrainz_manual_entity_receipt
FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions();

CREATE TRIGGER advance_musicbrainz_graph_revisions
AFTER INSERT OR UPDATE OF provider_id, retired_mbid OR DELETE ON public.musicbrainz_manual_release_receipt
FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions('release');
