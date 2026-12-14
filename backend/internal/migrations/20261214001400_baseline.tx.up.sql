-- Baseline for fresh installations. River owns its schema independently.
-- Functions precede tables in the schema dump; defer body checks within this transaction.
SET LOCAL check_function_bodies = false;

--
-- Name: advance_catalog_edge_revision(text, uuid, bigint); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.advance_catalog_edge_revision(scope text, owner_id uuid, observed bigint) RETURNS void
    LANGUAGE plpgsql
    AS $_$
DECLARE
    affected integer;
    current_xid xid8 := pg_current_xact_id();
BEGIN
    -- Other trigger calls in this transaction may have provisioned or already
    -- advanced this guard. Do not adopt a newer value written by anyone else.
    UPDATE public.catalog_edge_revision AS r
    SET revision = nextval('public.catalog_edge_revision_seq'),
        base_revision = CASE WHEN r.last_writer = current_xid THEN r.base_revision ELSE r.revision END,
        last_writer = current_xid
    WHERE r.scope = $1 AND r.owner_id = $2
        AND (r.revision = observed OR r.last_writer = current_xid);
    GET DIAGNOSTICS affected = ROW_COUNT;
    IF affected <> 1 THEN
        RAISE EXCEPTION 'catalog edge revision for %/% is missing or stale', scope, owner_id
            USING ERRCODE = '40001';
    END IF;
END;
$_$;


--
-- Name: advance_catalog_edge_revisions(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.advance_catalog_edge_revisions() RETURNS trigger
    LANGUAGE plpgsql STABLE
    AS $$
DECLARE
    key_scope text;
    reverse_scope text;
    old_owner uuid;
    new_owner uuid;
    old_reverse uuid;
    new_reverse uuid;
    guard record;
BEGIN
    CASE TG_TABLE_NAME
        WHEN 'release_track' THEN
            key_scope := 'edition';
            reverse_scope := 'recording_positions';
            IF TG_OP = 'UPDATE' THEN
                IF (OLD.release_id, OLD.track_id) IS DISTINCT FROM (NEW.release_id, NEW.track_id) THEN
                    old_owner := OLD.release_id;
                    new_owner := NEW.release_id;
                END IF;
                IF OLD.recording_id IS DISTINCT FROM NEW.recording_id THEN
                    old_reverse := OLD.recording_id;
                    new_reverse := NEW.recording_id;
                END IF;
            ELSIF TG_OP = 'INSERT' THEN
                new_owner := NEW.release_id;
                new_reverse := NEW.recording_id;
            ELSE
                old_owner := OLD.release_id;
                old_reverse := OLD.recording_id;
            END IF;
        WHEN 'provider_local_recording' THEN
            key_scope := 'recording_binding';
            reverse_scope := 'provider_recording';
            IF TG_OP <> 'INSERT' THEN
                old_owner := OLD.local_recording_id;
                old_reverse := OLD.provider_recording_id;
            END IF;
            IF TG_OP <> 'DELETE' THEN
                new_owner := NEW.local_recording_id;
                new_reverse := NEW.provider_recording_id;
            END IF;
        WHEN 'provider_local_release' THEN
            key_scope := 'provider_release';
            IF TG_OP <> 'INSERT' THEN old_owner := OLD.provider_release_id; END IF;
            IF TG_OP <> 'DELETE' THEN new_owner := NEW.provider_release_id; END IF;
        WHEN 'provider_local_track' THEN
            key_scope := 'provider_track';
            reverse_scope := 'track_binding';
            IF TG_OP <> 'INSERT' THEN
                old_owner := OLD.provider_track_id;
                old_reverse := OLD.local_track_id;
            END IF;
            IF TG_OP <> 'DELETE' THEN
                new_owner := NEW.provider_track_id;
                new_reverse := NEW.local_track_id;
            END IF;
        WHEN 'provider_release_track' THEN
            key_scope := 'provider_track';
            new_owner := NEW.id;
    END CASE;

    FOR guard IN
        SELECT keys.scope, keys.owner_id, r.revision
        FROM (
            SELECT DISTINCT scope, owner_id
            FROM (VALUES (key_scope, old_owner), (key_scope, new_owner),
                         (reverse_scope, old_reverse), (reverse_scope, new_reverse)) AS candidates(scope, owner_id)
            WHERE owner_id IS NOT NULL
        ) keys
        LEFT JOIN public.catalog_edge_revision r USING (scope, owner_id)
        ORDER BY keys.scope, keys.owner_id
    LOOP
        PERFORM public.advance_catalog_edge_revision(guard.scope, guard.owner_id, guard.revision);
    END LOOP;
    RETURN NULL;
END;
$$;


--
-- Name: advance_manual_track_revision(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.advance_manual_track_revision() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    before_id uuid;
    after_id uuid;
BEGIN
    IF TG_TABLE_NAME = 'local_track' THEN
        INSERT INTO public.manual_track_revision(track_id) VALUES (NEW.id);
        RETURN NULL;
    END IF;
    IF TG_OP='UPDATE' AND NEW IS NOT DISTINCT FROM OLD THEN RETURN NULL; END IF;
    IF TG_TABLE_NAME IN ('track_source','release_track') THEN
        IF TG_OP <> 'INSERT' THEN before_id := OLD.track_id; END IF;
        IF TG_OP <> 'DELETE' THEN after_id := NEW.track_id; END IF;
    ELSE
        IF TG_OP <> 'INSERT' THEN
            SELECT track_id INTO before_id FROM public.release_track WHERE id=OLD.position_id;
        END IF;
        IF TG_OP <> 'DELETE' THEN
            SELECT track_id INTO after_id FROM public.release_track WHERE id=NEW.position_id;
        END IF;
    END IF;
    UPDATE public.manual_track_revision SET revision=revision+1 WHERE track_id IN (before_id,after_id);
    RETURN NULL;
END;
$$;


--
-- Name: advance_musicbrainz_evidence_revision(uuid, text, text, bigint); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.advance_musicbrainz_evidence_revision(provider_source_id uuid, entity_kind text, provider_key text, observed bigint) RETURNS void
    LANGUAGE plpgsql
    AS $_$
DECLARE
    affected integer;
    current_xid xid8 := pg_current_xact_id();
BEGIN
    IF observed = 0 THEN
        INSERT INTO public.musicbrainz_evidence_revision
            (provider_source_id, entity_kind, provider_key, revision, last_writer, base_revision)
        VALUES ($1, $2, $3, nextval('public.catalog_edge_revision_seq'), current_xid, 0)
        ON CONFLICT ON CONSTRAINT musicbrainz_evidence_revision_pkey DO NOTHING;
        GET DIAGNOSTICS affected = ROW_COUNT;
        IF affected = 1 THEN
            RETURN;
        END IF;
    END IF;

    -- Multiple writes by this transaction advance the same guard but retain
    -- the revision (or absence) before its first mutation.
    UPDATE public.musicbrainz_evidence_revision AS r
    SET revision = nextval('public.catalog_edge_revision_seq'),
        base_revision = CASE WHEN r.last_writer = current_xid THEN r.base_revision ELSE r.revision END,
        last_writer = current_xid
    WHERE (r.provider_source_id, r.entity_kind, r.provider_key) = ($1, $2, $3)
      AND (r.revision = observed OR r.last_writer = current_xid);
    GET DIAGNOSTICS affected = ROW_COUNT;
    IF affected <> 1 THEN
        RAISE EXCEPTION 'MusicBrainz evidence revision for %/%/% is missing or stale', $1, $2, $3
            USING ERRCODE = '40001';
    END IF;
END;
$_$;


--
-- Name: advance_musicbrainz_evidence_revisions(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.advance_musicbrainz_evidence_revisions() RETURNS trigger
    LANGUAGE plpgsql STABLE
    AS $_$
DECLARE
    old_source uuid;
    new_source uuid;
    old_provider uuid;
    new_provider uuid;
    old_kind text;
    new_kind text;
    old_key text;
    new_key text;
    old_target text;
    new_target text;
    guard record;
BEGIN
    IF TG_OP <> 'INSERT' THEN old_source := OLD.provider_source_id; END IF;
    IF TG_OP <> 'DELETE' THEN new_source := NEW.provider_source_id; END IF;

    CASE TG_TABLE_NAME
        WHEN 'provider_response_cache' THEN
            -- Generation and fetch_order alone reserve work; they do not
            -- replace the accepted response. Preserve the exact lookup key.
            IF TG_OP = 'UPDATE' AND
               (OLD.provider_source_id, OLD.provider_id, OLD.cache_key, OLD.payload, OLD.fetched_at,
                OLD.revision, OLD.accepted_generation, OLD.accepted_payload_sha256, OLD.accepted_configuration_identity)
               IS NOT DISTINCT FROM
               (NEW.provider_source_id, NEW.provider_id, NEW.cache_key, NEW.payload, NEW.fetched_at,
                NEW.revision, NEW.accepted_generation, NEW.accepted_payload_sha256, NEW.accepted_configuration_identity) THEN
                RETURN NULL;
            END IF;
            IF TG_OP <> 'INSERT' AND (OLD.payload IS NOT NULL OR OLD.accepted_generation IS NOT NULL) THEN
                old_kind := split_part(OLD.cache_key, '-lookup:', 1);
                old_key := NULLIF(substr(OLD.cache_key, length(old_kind) + length('-lookup:') + 1), '');
            END IF;
            IF TG_OP <> 'DELETE' AND (NEW.payload IS NOT NULL OR NEW.accepted_generation IS NOT NULL) THEN
                new_kind := split_part(NEW.cache_key, '-lookup:', 1);
                new_key := NULLIF(substr(NEW.cache_key, length(new_kind) + length('-lookup:') + 1), '');
            END IF;
        WHEN 'provider_source_entity' THEN
            -- updated_at is row bookkeeping; last_successful_check_at is
            -- evidence freshness and does participate in the guard.
            IF TG_OP = 'UPDATE' AND
               (OLD.provider_source_id, OLD.provider_id, OLD.entity_kind, OLD.provider_key, OLD.name,
                OLD.fields, OLD.field_evidence, OLD.raw_source, OLD.authority, OLD.complete,
                OLD.fetch_order, OLD.content_revision, OLD.last_successful_check_at) IS NOT DISTINCT FROM
               (NEW.provider_source_id, NEW.provider_id, NEW.entity_kind, NEW.provider_key, NEW.name,
                NEW.fields, NEW.field_evidence, NEW.raw_source, NEW.authority, NEW.complete,
                NEW.fetch_order, NEW.content_revision, NEW.last_successful_check_at) THEN
                RETURN NULL;
            END IF;
            IF TG_OP <> 'INSERT' THEN
                old_kind := OLD.entity_kind;
                old_key := OLD.provider_key;
            END IF;
            IF TG_OP <> 'DELETE' THEN
                new_kind := NEW.entity_kind;
                new_key := NEW.provider_key;
            END IF;
        WHEN 'musicbrainz_lookup_issue' THEN
            IF TG_OP = 'UPDATE' AND OLD IS NOT DISTINCT FROM NEW THEN RETURN NULL; END IF;
            IF TG_OP <> 'INSERT' THEN
                old_kind := OLD.entity_kind;
                old_key := OLD.mbid::text;
            END IF;
            IF TG_OP <> 'DELETE' THEN
                new_kind := NEW.entity_kind;
                new_key := NEW.mbid::text;
            END IF;
            -- Pending-target readers depend on the redirect membership and
            -- freshness threshold, not on conflict classification or counters.
            IF TG_OP <> 'UPDATE' OR
               (OLD.provider_source_id, OLD.configuration_identity, OLD.entity_kind, OLD.mbid,
                OLD.status, OLD.replacement_mbid, OLD.observed_at) IS DISTINCT FROM
               (NEW.provider_source_id, NEW.configuration_identity, NEW.entity_kind, NEW.mbid,
                NEW.status, NEW.replacement_mbid, NEW.observed_at) THEN
                IF TG_OP <> 'INSERT' AND OLD.status = 'replacement_pending' THEN
                    old_target := OLD.replacement_mbid::text;
                END IF;
                IF TG_OP <> 'DELETE' AND NEW.status = 'replacement_pending' THEN
                    new_target := NEW.replacement_mbid::text;
                END IF;
            END IF;
    END CASE;

    IF TG_TABLE_NAME <> 'musicbrainz_lookup_issue' THEN
        IF old_key IS NOT NULL THEN old_provider := OLD.provider_id; END IF;
        IF new_key IS NOT NULL THEN new_provider := NEW.provider_id; END IF;
    END IF;

    FOR guard IN
        SELECT keys.provider_source_id, keys.entity_kind, keys.provider_key, COALESCE(r.revision, 0) AS revision
        FROM (
            SELECT DISTINCT provider_source_id, entity_kind, provider_key
            FROM (VALUES (old_source, old_kind, old_key, old_provider), (new_source, new_kind, new_key, new_provider),
                         (old_source, old_kind, old_target, old_provider), (new_source, new_kind, new_target, new_provider))
                AS candidates(provider_source_id, entity_kind, provider_key, provider_id)
            WHERE entity_kind IN ('artist', 'release', 'recording') AND provider_key IS NOT NULL
              AND (TG_TABLE_NAME = 'musicbrainz_lookup_issue' OR public.is_musicbrainz_evidence_provider(provider_id))
              AND (TG_TABLE_NAME <> 'provider_response_cache' OR (
                   provider_key ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                   AND provider_key <> '00000000-0000-0000-0000-000000000000'
              ))
        ) keys
        LEFT JOIN public.musicbrainz_evidence_revision r USING (provider_source_id, entity_kind, provider_key)
        ORDER BY keys.provider_source_id, keys.entity_kind, keys.provider_key
    LOOP
        PERFORM public.advance_musicbrainz_evidence_revision(
            guard.provider_source_id, guard.entity_kind, guard.provider_key, guard.revision);
    END LOOP;
    RETURN NULL;
END;
$_$;


--
-- Name: advance_musicbrainz_graph_revision(uuid, text, text, bigint); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.advance_musicbrainz_graph_revision(provider_id uuid, entity_kind text, provider_key text, observed bigint) RETURNS void
    LANGUAGE plpgsql
    AS $_$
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
$_$;


--
-- Name: advance_musicbrainz_graph_revisions(); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: advance_provider_layout_revisions(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.advance_provider_layout_revisions() RETURNS trigger
    LANGUAGE plpgsql STABLE
    AS $$
DECLARE
    old_release uuid;
    new_release uuid;
    old_recording uuid;
    new_recording uuid;
    old_track uuid;
    new_track uuid;
    guard record;
BEGIN
    CASE TG_TABLE_NAME
        WHEN 'provider_release' THEN
            new_release := NEW.id;
        WHEN 'provider_recording' THEN
            new_recording := NEW.id;
        ELSE
            IF TG_OP <> 'INSERT' THEN
                old_release := OLD.release_id;
                old_recording := OLD.recording_id;
            END IF;
            IF TG_OP <> 'DELETE' THEN
                new_release := NEW.release_id;
                new_recording := NEW.recording_id;
            END IF;
            IF TG_TABLE_NAME = 'provider_source_release_track' THEN
                IF TG_OP <> 'INSERT' THEN old_track := OLD.track_id; END IF;
                IF TG_OP <> 'DELETE' THEN new_track := NEW.track_id; END IF;
            ELSIF TG_OP = 'UPDATE' THEN
                -- On identity change the old guard is retired; advance only
                -- the new guard, which the earlier owner trigger provisioned.
                new_track := NEW.id;
            END IF;
    END CASE;

    FOR guard IN
        SELECT keys.scope, keys.owner_id, r.revision
        FROM (
            SELECT DISTINCT scope, owner_id
            FROM (VALUES ('release_layout', old_release), ('release_layout', new_release),
                         ('recording_layout', old_recording), ('recording_layout', new_recording),
                         ('track_layout', old_track), ('track_layout', new_track)) AS candidates(scope, owner_id)
            WHERE owner_id IS NOT NULL
        ) keys
        LEFT JOIN public.catalog_edge_revision r USING (scope, owner_id)
        ORDER BY keys.scope, keys.owner_id
    LOOP
        PERFORM public.advance_catalog_edge_revision(guard.scope, guard.owner_id, guard.revision);
    END LOOP;
    RETURN NULL;
END;
$$;


--
-- Name: advance_publication_owner_revision(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.advance_publication_owner_revision() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO public.publication_owner_revision AS r(position_id, revision)
    SELECT id, 1 FROM public.release_track
    WHERE id = CASE WHEN TG_OP = 'DELETE' THEN OLD.position_id ELSE NEW.position_id END
    ON CONFLICT (position_id) DO UPDATE SET revision = r.revision + 1;
    RETURN NULL;
END;
$$;


--
-- Name: advance_release_track_edition_revisions(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.advance_release_track_edition_revisions() RETURNS trigger
    LANGUAGE plpgsql STABLE
    AS $$
DECLARE
    old_track uuid;
    new_track uuid;
    guard record;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        old_track := OLD.track_id;
    END IF;
    IF TG_OP <> 'DELETE' THEN
        new_track := NEW.track_id;
    END IF;

    FOR guard IN
        SELECT keys.track_id, r.revision
        FROM (SELECT old_track AS track_id UNION SELECT new_track) keys
        LEFT JOIN public.track_edition_revision r USING (track_id)
        WHERE keys.track_id IS NOT NULL
        ORDER BY keys.track_id
    LOOP
        PERFORM public.advance_track_edition_revision(guard.track_id, guard.revision);
    END LOOP;
    RETURN NULL;
END;
$$;


--
-- Name: advance_track_edition_revision(uuid, bigint); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.advance_track_edition_revision(affected_track uuid, observed bigint) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    affected integer;
    current_xid xid8 := pg_current_xact_id();
BEGIN
    -- This statement can see earlier writes by its own trigger calls,
    -- including provisioning a new guard. It must not adopt a newer value
    -- written by any other transaction.
    UPDATE public.track_edition_revision
    SET revision = revision + 1, last_writer = current_xid
    WHERE track_id = affected_track AND (revision = observed OR last_writer = current_xid);
    GET DIAGNOSTICS affected = ROW_COUNT;
    IF affected <> 1 THEN
        RAISE EXCEPTION 'track edition revision for % is missing or stale', affected_track
            USING ERRCODE = '40001';
    END IF;
END;
$$;


--
-- Name: assert_local_recording_has_release_track(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.assert_local_recording_has_release_track(p_recording_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    has_release_track boolean;
BEGIN
    -- Serialize checks for this recording, including checks under repeatable-read isolation.
    UPDATE public.local_recording SET id = id WHERE id = p_recording_id;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    SELECT EXISTS (
        SELECT 1 FROM public.release_track WHERE recording_id = p_recording_id
    ) INTO has_release_track;
    IF NOT has_release_track THEN
        RAISE EXCEPTION USING
            ERRCODE = '23514',
            MESSAGE = 'local recording must have at least one release track';
    END IF;
END
$$;


--
-- Name: assert_local_release_has_artist(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.assert_local_release_has_artist(p_release_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    has_artist boolean;
BEGIN
    -- Serialize checks for this release, including checks under repeatable-read isolation.
    UPDATE public.local_release SET id = id WHERE id = p_release_id;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    SELECT EXISTS (
        SELECT 1 FROM public.release_artist WHERE release_id = p_release_id
    ) INTO has_artist;
    IF NOT has_artist THEN
        RAISE EXCEPTION USING
            ERRCODE = '23514',
            MESSAGE = 'local release must have at least one release artist';
    END IF;
END
$$;


--
-- Name: assert_source_cleanup_root_abandonment_retired(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.assert_source_cleanup_root_abandonment_retired(p_original_operation_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE receipt public.source_cleanup_root_abandonment%ROWTYPE;
BEGIN
    SELECT * INTO receipt FROM public.source_cleanup_root_abandonment
      WHERE original_operation_id=p_original_operation_id AND transaction_id=pg_current_xact_id();
    IF NOT FOUND THEN RAISE EXCEPTION 'source cleanup root retirement lacks its current-transaction receipt' USING ERRCODE='23514'; END IF;
    IF EXISTS (SELECT 1 FROM public.source_root WHERE id=receipt.root_id)
       OR COALESCE((SELECT to_jsonb(p) FROM public.release_track p WHERE p.id=(receipt.evidence->>'position_id')::uuid),'null'::jsonb)
          IS DISTINCT FROM receipt.evidence->'position'
       OR EXISTS (SELECT 1 FROM public.publication_source_hold WHERE source_root_id=receipt.root_id)
       OR EXISTS (SELECT 1 FROM public.source_cleanup_owner WHERE source_root_id=receipt.root_id)
       OR EXISTS (SELECT 1 FROM public.operation WHERE id=p_original_operation_id)
       OR EXISTS (SELECT 1 FROM public.publication_execution_claim WHERE operation_id=p_original_operation_id)
       OR (receipt.evidence->'retry_operation' IS NOT NULL AND receipt.evidence->'retry_operation'<>'null'::jsonb
           AND EXISTS (SELECT 1 FROM public.operation WHERE id=(receipt.evidence#>>'{retry_operation,id}')::uuid))
       OR (receipt.evidence->'retry_operation' IS NOT NULL AND receipt.evidence->'retry_operation'<>'null'::jsonb
           AND EXISTS (SELECT 1 FROM public.publication_execution_claim WHERE operation_id=(receipt.evidence#>>'{retry_operation,id}')::uuid))
       OR EXISTS (SELECT 1 FROM public.source_cleanup_item WHERE operation_id=p_original_operation_id)
       OR EXISTS (SELECT 1 FROM public.source_cleanup_owner WHERE operation_id=p_original_operation_id)
       OR EXISTS (SELECT 1 FROM public.source_cleanup_explicit_retry WHERE original_operation_id=p_original_operation_id)
       OR EXISTS (SELECT 1 FROM public.source_cleanup_recovery_state WHERE original_operation_id=p_original_operation_id)
       OR EXISTS (SELECT 1 FROM public.source_cleanup_recovery_item WHERE original_operation_id=p_original_operation_id)
       OR EXISTS (SELECT 1 FROM public.source_cleanup_frontier_transfer_proof WHERE original_operation_id=p_original_operation_id) THEN
        RAISE EXCEPTION 'source cleanup root abandonment graph is not fully retired' USING ERRCODE='23514';
    END IF;
     IF EXISTS (SELECT 1 FROM jsonb_array_elements(receipt.evidence->'retry_resolutions') e(value)
         JOIN public.source_cleanup_explicit_retry_resolution r ON to_jsonb(r)=e.value)
        OR EXISTS (SELECT 1 FROM jsonb_array_elements(receipt.evidence->'retry_resolutions') e(value)
         WHERE EXISTS (SELECT 1 FROM public.source_cleanup_explicit_retry_resolution r
           WHERE r.retry_id=(e.value->>'retry_id')::uuid AND r.item_id=(e.value->>'item_id')::uuid))
        OR EXISTS (SELECT 1 FROM jsonb_array_elements(receipt.evidence->'retry_items') e(value)
        JOIN public.source_cleanup_explicit_retry_item i ON to_jsonb(i)=e.value)
       OR EXISTS (SELECT 1 FROM jsonb_array_elements(receipt.evidence->'items') e(value)
        JOIN public.source_cleanup_item i ON i.id=(e.value->>'id')::uuid AND i.operation_id=(e.value->>'operation_id')::uuid)
       OR EXISTS (SELECT 1 FROM jsonb_array_elements(receipt.evidence->'owners') e(value)
        JOIN public.source_cleanup_owner o ON o.item_id=(e.value->>'item_id')::uuid AND o.operation_id=(e.value->>'operation_id')::uuid)
       OR EXISTS (SELECT 1 FROM jsonb_array_elements(receipt.evidence->'retry_items') e(value)
        WHERE EXISTS (SELECT 1 FROM public.source_cleanup_explicit_retry_item i
          WHERE i.retry_id=(e.value->>'retry_id')::uuid AND i.item_id=(e.value->>'item_id')::uuid))
       OR EXISTS (SELECT 1 FROM public.source_cleanup_explicit_retry g
          WHERE g.original_operation_id=p_original_operation_id)
       OR (receipt.evidence->'retry_grant' IS NOT NULL AND receipt.evidence->'retry_grant'<>'null'::jsonb
           AND EXISTS (SELECT 1 FROM public.source_cleanup_explicit_retry g
             WHERE g.id=(receipt.evidence#>>'{retry_grant,id}')::uuid OR
                   (g.original_operation_id=p_original_operation_id AND g.recovery_operation_id=(receipt.evidence#>>'{retry_grant,recovery_operation_id}')::uuid)))
       OR EXISTS (SELECT 1 FROM public.source_cleanup_recovery_state s
          WHERE s.original_operation_id=p_original_operation_id)
       OR EXISTS (SELECT 1 FROM public.source_cleanup_recovery_item r
          WHERE r.original_operation_id=p_original_operation_id)
       OR EXISTS (SELECT 1 FROM public.source_cleanup_frontier_transfer_proof p
          WHERE p.original_operation_id=p_original_operation_id)
       OR EXISTS (SELECT 1 FROM jsonb_array_elements(receipt.evidence->'river_jobs') e(value)
          JOIN public.river_job j ON j.id=(e.value->>'id')::bigint
          WHERE j.kind IS DISTINCT FROM e.value->>'kind' OR j.args IS DISTINCT FROM e.value->'args')
       OR EXISTS (SELECT 1 FROM jsonb_array_elements(receipt.evidence->'river_jobs') e(value)
        JOIN public.river_job j ON j.id=(e.value->>'id')::bigint
        WHERE j.state IN ('running','available','pending','retryable','scheduled')) THEN
        RAISE EXCEPTION 'source cleanup root abandonment retained child evidence or runnable delivery' USING ERRCODE='23514';
    END IF;
    IF EXISTS (SELECT 1 FROM public.river_job j WHERE j.state IN ('running','available','pending','retryable','scheduled')
        AND ((j.kind='cleanup_publication_sources_v1' AND j.args->>'operation_id'=p_original_operation_id::text)
          OR (j.kind='retry_publication_sources_v1' AND j.args->>'operation_id'=receipt.evidence#>>'{retry_operation,id}'))) THEN
        RAISE EXCEPTION 'source cleanup root abandonment left an associated runnable delivery' USING ERRCODE='23514';
    END IF;
    IF (SELECT output_epoch FROM public.publication_namespace_state WHERE singleton=true)
       IS DISTINCT FROM (receipt.evidence->>'epoch')::uuid THEN
        RAISE EXCEPTION 'source cleanup root abandonment changed publication namespace epoch' USING ERRCODE='23514';
    END IF;
    IF COALESCE((SELECT to_jsonb(p) FROM public.track_publication p WHERE p.position_id=(receipt.evidence->>'position_id')::uuid),'null'::jsonb)
       IS DISTINCT FROM receipt.evidence->'current_publication'
       OR COALESCE((SELECT jsonb_agg(to_jsonb(r) ORDER BY r.namespace_claim_id,r.position_id,r.generation)
          FROM public.publication_namespace_reservation r WHERE r.position_id=(receipt.evidence->>'position_id')::uuid OR r.namespace_claim_id IN
            (SELECT c.id FROM public.publication_namespace_claim c WHERE c.owner_position_id=(receipt.evidence->>'position_id')::uuid
              OR EXISTS (SELECT 1 FROM public.publication_namespace_reservation owned
                WHERE owned.namespace_claim_id=c.id AND owned.position_id=(receipt.evidence->>'position_id')::uuid))),'[]'::jsonb)
          IS DISTINCT FROM receipt.evidence->'namespace_reservations'
       OR COALESCE((SELECT jsonb_agg(to_jsonb(c) ORDER BY c.id) FROM public.publication_namespace_claim c
          WHERE c.owner_position_id=(receipt.evidence->>'position_id')::uuid OR EXISTS
            (SELECT 1 FROM public.publication_namespace_reservation r WHERE r.namespace_claim_id=c.id
              AND r.position_id=(receipt.evidence->>'position_id')::uuid)),'[]'::jsonb)
          IS DISTINCT FROM receipt.evidence->'namespace_claims' THEN
        RAISE EXCEPTION 'source cleanup root abandonment changed current publication namespace authority' USING ERRCODE='23514';
    END IF;
END $$;


--
-- Name: capture_source_cleanup_root_abandonment(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.capture_source_cleanup_root_abandonment() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE root_row public.source_root%ROWTYPE;
        position_row public.release_track%ROWTYPE;
        original public.operation%ROWTYPE;
        original_claim public.publication_execution_claim%ROWTYPE;
        retry public.source_cleanup_explicit_retry%ROWTYPE;
        retry_operation public.operation%ROWTYPE;
        retry_claim public.publication_execution_claim%ROWTYPE;
        v_epoch uuid;
        v_position_id uuid;
        location_count bigint;
        claim_count integer;
        recovery_claim_count integer;
        position_count integer;
        has_running_job boolean := false;
        job record;
        canonical jsonb;
BEGIN
    IF TG_OP <> 'INSERT' OR NEW.transaction_id IS DISTINCT FROM pg_current_xact_id()
       OR NEW.created_at IS DISTINCT FROM transaction_timestamp()
       OR NEW.evidence IS DISTINCT FROM '{}'::jsonb
       OR NEW.original_operation_id='00000000-0000-0000-0000-000000000000'::uuid
       OR NEW.root_id='00000000-0000-0000-0000-000000000000'::uuid THEN
        RAISE EXCEPTION 'source cleanup root abandonment receipt must be caller-empty and database-authored' USING ERRCODE='23514';
    END IF;

    -- Match root deletion's lock order; the validator is also safe when called
    -- directly because it reacquires every coordination gate.
    PERFORM pg_advisory_xact_lock(1297371734, 94017);
    PERFORM pg_advisory_xact_lock(1297371734, 3);
    PERFORM pg_advisory_xact_lock(1297371734, 4);
    IF EXISTS (SELECT 1 FROM public.output_reset_journal WHERE state <> 'finished') THEN
        RAISE EXCEPTION 'source cleanup root abandonment is blocked by output reset recovery' USING ERRCODE='23514';
    END IF;
    SELECT * INTO root_row FROM public.source_root WHERE id=NEW.root_id FOR UPDATE;
    IF NOT FOUND OR root_row.configured_path IS DISTINCT FROM NEW.confirmed_path THEN
        RAISE EXCEPTION 'source cleanup root abandonment confirmation does not match current root' USING ERRCODE='23514';
    END IF;
    SELECT count(*) INTO location_count FROM public.source_location WHERE source_root_id=NEW.root_id;
    IF location_count <> NEW.confirmed_location_count THEN
        RAISE EXCEPTION 'source cleanup root abandonment location confirmation changed' USING ERRCODE='23514';
    END IF;

    SELECT output_epoch INTO v_epoch FROM public.publication_namespace_state WHERE singleton=true FOR UPDATE;
    SELECT count(DISTINCT item.position_id) INTO position_count FROM public.source_cleanup_item item WHERE item.operation_id=NEW.original_operation_id;
    SELECT DISTINCT item.position_id INTO v_position_id
      FROM public.source_cleanup_item item WHERE item.operation_id=NEW.original_operation_id;
    IF position_count <> 1 OR v_position_id IS NULL THEN
        RAISE EXCEPTION 'source cleanup abandonment requires a complete nonempty cleanup graph' USING ERRCODE='23514';
    END IF;
    SELECT * INTO position_row FROM public.release_track WHERE id=v_position_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'source cleanup abandonment publication position is missing' USING ERRCODE='23514';
    END IF;
    SELECT * INTO original FROM public.operation WHERE id=NEW.original_operation_id FOR UPDATE;
    IF NOT FOUND OR original.kind <> 'cleanup_publication_sources_v1' OR original.state <> 'failed'
       OR original.stage <> 'cleanup_recovery_required' OR original.finished_at IS NULL
       OR original.safe_error IS NULL OR btrim(original.safe_error)='' OR original.river_job_id IS NULL
       OR original.attempt < 1 OR original.input_snapshot->>'position_id' IS DISTINCT FROM v_position_id::text
       OR original.input_snapshot->>'output_epoch' IS DISTINCT FROM v_epoch::text THEN
        RAISE EXCEPTION 'source cleanup original operation is not a valid failed recovery owner' USING ERRCODE='23514';
    END IF;
    SELECT count(*) INTO claim_count FROM public.publication_execution_claim WHERE operation_id=original.id;
    SELECT * INTO original_claim FROM public.publication_execution_claim
      WHERE operation_id=original.id ORDER BY application_attempt FOR UPDATE;
    IF claim_count <> 1 OR original_claim.state <> 'recovery_required'
       OR original_claim.application_attempt <> original.attempt
       OR original_claim.river_job_id <> original.river_job_id
       OR original_claim.epoch <> v_epoch OR original_claim.river_attempt <= 0
       OR original_claim.claim_uuid='00000000-0000-0000-0000-000000000000'::uuid
       OR original_claim.boot_uuid='00000000-0000-0000-0000-000000000000'::uuid
       OR original_claim.delivery_token='' THEN
        RAISE EXCEPTION 'source cleanup original recovery claim is not exact' USING ERRCODE='23514';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.source_cleanup_item WHERE operation_id=original.id)
       OR EXISTS (
          SELECT 1 FROM public.source_cleanup_item item
          LEFT JOIN public.source_cleanup_owner owner ON owner.item_id=item.id
          WHERE item.operation_id=original.id AND (owner.item_id IS NULL OR owner.operation_id<>original.id
            OR owner.application_attempt<>original.attempt OR owner.river_job_id<>original.river_job_id
            OR item.position_id<>v_position_id OR item.epoch<>v_epoch
            OR owner.source_location_id IS NULL OR owner.work_id IS NULL
            OR owner.source_root_id IS NULL
            OR item.source_snapshot->>'source_root_id' IS DISTINCT FROM owner.source_root_id::text
            OR item.source_snapshot->>'source_location_id' IS DISTINCT FROM owner.source_location_id::text
            OR item.source_snapshot->>'work_id' IS DISTINCT FROM owner.work_id::text
            OR NOT EXISTS (SELECT 1 FROM public.source_location location
                WHERE location.id=owner.source_location_id AND location.source_root_id=owner.source_root_id)
            OR NOT EXISTS (SELECT 1 FROM public.source_analysis_work work
                WHERE work.id=owner.work_id AND work.source_root_id=owner.source_root_id
                  AND work.location_id=owner.source_location_id))
       )
       OR EXISTS (SELECT 1 FROM public.source_cleanup_owner owner
          WHERE owner.operation_id=original.id AND NOT EXISTS
            (SELECT 1 FROM public.source_cleanup_item item WHERE item.id=owner.item_id AND item.operation_id=original.id))
       OR NOT EXISTS (SELECT 1 FROM public.source_cleanup_owner WHERE operation_id=original.id AND source_root_id=NEW.root_id) THEN
        RAISE EXCEPTION 'source cleanup owners do not exactly cover the failed original graph and requested root' USING ERRCODE='23514';
    END IF;

    SELECT * INTO retry FROM public.source_cleanup_explicit_retry WHERE original_operation_id=original.id FOR UPDATE;
    IF FOUND THEN
        SELECT * INTO retry_operation FROM public.operation WHERE id=retry.recovery_operation_id FOR UPDATE;
        IF retry.position_id<>v_position_id OR retry.epoch<>v_epoch
           OR retry.original_application_attempt<>original.attempt OR retry.original_river_job_id<>original.river_job_id
           OR retry.original_claim_uuid<>original_claim.claim_uuid
           OR retry_operation.kind<>'retry_publication_sources_v1' OR retry_operation.state<>'failed'
            OR retry_operation.input_snapshot->>'position_id' IS DISTINCT FROM v_position_id::text
            OR retry_operation.input_snapshot->>'output_epoch' IS DISTINCT FROM v_epoch::text
           OR retry_operation.input_snapshot->>'original_operation_id' IS DISTINCT FROM original.id::text
           OR retry_operation.input_snapshot->>'original_claim_uuid' IS DISTINCT FROM original_claim.claim_uuid::text
           OR (SELECT count(*) FROM public.source_cleanup_explicit_retry_item WHERE retry_id=retry.id) <>
              (SELECT count(*) FROM public.source_cleanup_item WHERE operation_id=original.id)
           OR EXISTS (SELECT 1 FROM public.source_cleanup_item item
               LEFT JOIN public.source_cleanup_owner owner ON owner.item_id=item.id
               LEFT JOIN public.source_cleanup_explicit_retry_item binding ON binding.retry_id=retry.id
                 AND binding.original_operation_id=item.operation_id AND binding.item_id=item.id AND binding.owner_uuid=owner.owner_uuid
               WHERE item.operation_id=original.id AND binding.item_id IS NULL) THEN
            RAISE EXCEPTION 'source cleanup retry grant or item binding is not exact' USING ERRCODE='23514';
        END IF;
        SELECT count(*) INTO recovery_claim_count FROM public.publication_execution_claim WHERE operation_id=retry.recovery_operation_id;
        IF retry.consumed_claim_uuid IS NOT NULL THEN
            SELECT * INTO retry_claim FROM public.publication_execution_claim
              WHERE operation_id=retry.recovery_operation_id ORDER BY application_attempt FOR UPDATE;
            IF recovery_claim_count<>1 OR retry_claim.state<>'recovery_required'
               OR retry_claim.application_attempt<>retry.consumed_application_attempt
               OR retry_claim.river_job_id<>retry.consumed_river_job_id
               OR retry_claim.claim_uuid<>retry.consumed_claim_uuid
               OR retry_claim.epoch<>v_epoch OR retry_claim.epoch<>retry.epoch
               OR retry_claim.river_attempt<=0
               OR retry_claim.claim_uuid='00000000-0000-0000-0000-000000000000'::uuid
               OR retry_claim.boot_uuid='00000000-0000-0000-0000-000000000000'::uuid
               OR retry_claim.delivery_token=''
               OR retry_operation.attempt<>retry.consumed_application_attempt
               OR retry_operation.river_job_id IS DISTINCT FROM retry.consumed_river_job_id
               OR NOT EXISTS (SELECT 1 FROM public.river_job retry_job
                   WHERE retry_job.id=retry.consumed_river_job_id
                     AND retry_job.kind='retry_publication_sources_v1'
                     AND retry_job.args->>'operation_id'=retry.recovery_operation_id::text)
               OR retry_operation.finished_at IS NULL OR retry_operation.safe_error IS NULL
               OR btrim(retry_operation.safe_error)=''
               OR retry_operation.stage<>'cleanup_retry_recovery_required' THEN
                RAISE EXCEPTION 'consumed source cleanup retry lacks its exact returned recovery claim' USING ERRCODE='23514';
            END IF;
            IF EXISTS (SELECT 1 FROM public.source_cleanup_explicit_retry_resolution resolution
                WHERE resolution.retry_id=retry.id AND
                  (resolution.recovery_operation_id<>retry.recovery_operation_id
                   OR resolution.application_attempt<>retry.consumed_application_attempt
                   OR resolution.river_job_id<>retry.consumed_river_job_id
                   OR resolution.claim_uuid<>retry.consumed_claim_uuid)) THEN
                RAISE EXCEPTION 'source cleanup retry resolutions do not match the consumed recovery delivery' USING ERRCODE='23514';
            END IF;
        ELSIF retry.consumed_application_attempt IS NOT NULL OR retry.consumed_river_job_id IS NOT NULL
           OR recovery_claim_count<>0
           OR EXISTS (SELECT 1 FROM public.source_cleanup_explicit_retry_resolution WHERE retry_id=retry.id) THEN
            RAISE EXCEPTION 'unconsumed source cleanup retry has partial or resolution evidence' USING ERRCODE='23514';
        END IF;
        IF retry.frontier_revision IS NULL THEN
            IF EXISTS (SELECT 1 FROM public.source_cleanup_recovery_state WHERE original_operation_id=original.id)
               OR EXISTS (SELECT 1 FROM public.source_cleanup_recovery_item WHERE original_operation_id=original.id) THEN
                RAISE EXCEPTION 'source cleanup retry has an unpinned frontier' USING ERRCODE='23514';
            END IF;
        ELSIF NOT EXISTS (SELECT 1 FROM public.source_cleanup_recovery_state state
             WHERE state.original_operation_id=original.id AND state.revision=retry.frontier_revision
               AND (SELECT count(*) FROM public.source_cleanup_recovery_item i WHERE i.original_operation_id=original.id)=
                   (SELECT count(*) FROM public.source_cleanup_item i WHERE i.operation_id=original.id)
               AND NOT EXISTS (SELECT 1 FROM public.source_cleanup_item i
                   WHERE i.operation_id=original.id AND NOT EXISTS (SELECT 1 FROM public.source_cleanup_recovery_item r
                       WHERE r.original_operation_id=original.id AND r.item_id=i.id))
               AND NOT EXISTS (SELECT 1 FROM public.source_cleanup_recovery_item r
                   WHERE r.original_operation_id=original.id AND NOT EXISTS
                     (SELECT 1 FROM jsonb_array_elements(state.proof->'folded_items') f(value) WHERE f.value=to_jsonb(r)))) THEN
            RAISE EXCEPTION 'source cleanup retry frontier is not the exact pinned original-item frontier' USING ERRCODE='23514';
        END IF;
        IF EXISTS (SELECT 1 FROM public.source_cleanup_frontier_transfer_proof WHERE original_operation_id=original.id) THEN
            RAISE EXCEPTION 'source cleanup retry has an in-flight frontier transfer' USING ERRCODE='23514';
        END IF;
    END IF;

    -- Lock every associated delivery in stable ID order, including ID-only
    -- River payloads. A recorded ID with the wrong kind or arguments is unsafe.
    FOR job IN SELECT id,kind,args,state FROM public.river_job
        WHERE id=original.river_job_id OR
          (kind='cleanup_publication_sources_v1' AND args->>'operation_id'=original.id::text) OR
          (retry.recovery_operation_id IS NOT NULL AND
            (id=(SELECT river_job_id FROM public.operation WHERE id=retry.recovery_operation_id) OR
             (kind='retry_publication_sources_v1' AND args->>'operation_id'=retry.recovery_operation_id::text)))
        ORDER BY id FOR UPDATE
    LOOP
        IF (job.id=original.river_job_id AND (job.kind IS DISTINCT FROM 'cleanup_publication_sources_v1' OR job.args->>'operation_id' IS DISTINCT FROM original.id::text))
           OR (retry.recovery_operation_id IS NOT NULL AND job.id=(SELECT river_job_id FROM public.operation WHERE id=retry.recovery_operation_id)
               AND (job.kind IS DISTINCT FROM 'retry_publication_sources_v1' OR job.args->>'operation_id' IS DISTINCT FROM retry.recovery_operation_id::text)) THEN
            RAISE EXCEPTION 'source cleanup abandonment has a conflicting River delivery identity' USING ERRCODE='23514';
        END IF;
        IF job.state='running' THEN
            has_running_job := true;
        END IF;
    END LOOP;

    canonical := jsonb_build_object(
      'version',1,'root_id',NEW.root_id,'root',to_jsonb(root_row),
      'original_operation_id',original.id,'original_operation',to_jsonb(original),
      'position',to_jsonb(position_row),
      'original_claim',to_jsonb(original_claim),
      'items',COALESCE((SELECT jsonb_agg(to_jsonb(i) ORDER BY i.id) FROM public.source_cleanup_item i WHERE i.operation_id=original.id),'[]'::jsonb),
      'owners',COALESCE((SELECT jsonb_agg(to_jsonb(o) ORDER BY o.item_id) FROM public.source_cleanup_owner o WHERE o.operation_id=original.id),'[]'::jsonb),
      'retry_grant',(SELECT to_jsonb(r) FROM public.source_cleanup_explicit_retry r WHERE r.original_operation_id=original.id),
      'retry_operation',(SELECT to_jsonb(o) FROM public.operation o JOIN public.source_cleanup_explicit_retry r ON r.recovery_operation_id=o.id WHERE r.original_operation_id=original.id),
      'retry_claim',(SELECT to_jsonb(c) FROM public.publication_execution_claim c JOIN public.source_cleanup_explicit_retry r ON r.recovery_operation_id=c.operation_id WHERE r.original_operation_id=original.id),
      'retry_items',COALESCE((SELECT jsonb_agg(to_jsonb(i) ORDER BY i.item_id) FROM public.source_cleanup_explicit_retry_item i JOIN public.source_cleanup_explicit_retry r ON r.id=i.retry_id WHERE r.original_operation_id=original.id),'[]'::jsonb),
      'retry_resolutions',COALESCE((SELECT jsonb_agg(to_jsonb(r) ORDER BY r.item_id) FROM public.source_cleanup_explicit_retry_resolution r JOIN public.source_cleanup_explicit_retry g ON g.id=r.retry_id WHERE g.original_operation_id=original.id),'[]'::jsonb),
      'recovery_state',(SELECT to_jsonb(s) FROM public.source_cleanup_recovery_state s WHERE s.original_operation_id=original.id),
      'recovery_items',COALESCE((SELECT jsonb_agg(to_jsonb(i) ORDER BY i.item_id) FROM public.source_cleanup_recovery_item i WHERE i.original_operation_id=original.id),'[]'::jsonb),
      'river_jobs',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',j.id,'kind',j.kind,'args',j.args,'state',j.state) ORDER BY j.id)
          FROM public.river_job j WHERE j.id=original.river_job_id OR
            (j.kind='cleanup_publication_sources_v1' AND j.args->>'operation_id'=original.id::text) OR
            (retry.recovery_operation_id IS NOT NULL AND (j.id=(SELECT river_job_id FROM public.operation WHERE id=retry.recovery_operation_id)
              OR (j.kind='retry_publication_sources_v1' AND j.args->>'operation_id'=retry.recovery_operation_id::text)))),'[]'::jsonb),
      'position_id',v_position_id,'epoch',v_epoch,
      'current_publication',(SELECT to_jsonb(p) FROM public.track_publication p WHERE p.position_id=v_position_id),
      'namespace_reservations',COALESCE((SELECT jsonb_agg(to_jsonb(r) ORDER BY r.namespace_claim_id,r.position_id,r.generation)
          FROM public.publication_namespace_reservation r WHERE r.position_id=v_position_id OR r.namespace_claim_id IN
            (SELECT c.id FROM public.publication_namespace_claim c WHERE c.owner_position_id=v_position_id
              OR EXISTS (SELECT 1 FROM public.publication_namespace_reservation owned
                WHERE owned.namespace_claim_id=c.id AND owned.position_id=v_position_id))),'[]'::jsonb),
      'namespace_claims',COALESCE((SELECT jsonb_agg(to_jsonb(c) ORDER BY c.id) FROM public.publication_namespace_claim c
          WHERE c.owner_position_id=v_position_id OR EXISTS (SELECT 1 FROM public.publication_namespace_reservation r
            WHERE r.namespace_claim_id=c.id AND r.position_id=v_position_id)),'[]'::jsonb));
    IF has_running_job THEN
        RAISE EXCEPTION 'source cleanup abandonment has a running River delivery' USING ERRCODE='23514';
    END IF;
    NEW.evidence := canonical;
    RETURN NEW;
END $$;


--
-- Name: check_local_recording_release_track_parent(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.check_local_recording_release_track_parent() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.id IS NOT DISTINCT FROM OLD.id THEN
        RETURN NULL;
    END IF;
    PERFORM public.assert_local_recording_has_release_track(NEW.id);
    RETURN NULL;
END
$$;


--
-- Name: check_local_release_artist_parent(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.check_local_release_artist_parent() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.id IS NOT DISTINCT FROM OLD.id THEN
        RETURN NULL;
    END IF;
    PERFORM public.assert_local_release_has_artist(NEW.id);
    RETURN NULL;
END
$$;


--
-- Name: check_manual_matching_receipt_retirement(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.check_manual_matching_receipt_retirement() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    receipt public.manual_matching_receipt%ROWTYPE;
    owner_operation public.operation%ROWTYPE;
    authorized_release boolean;
BEGIN
    SELECT * INTO receipt FROM public.manual_matching_receipt WHERE request_id = NEW.request_id;
    IF NOT FOUND OR receipt.retired_by_operation_id IS NULL THEN
        RETURN NULL;
    END IF;
    SELECT * INTO owner_operation FROM public.operation WHERE id = receipt.retired_by_operation_id;
    authorized_release :=
        (owner_operation.input_snapshot->'scope'->>'kind'='release'
         AND owner_operation.input_snapshot->'scope'->>'release_id'=receipt.original_local_release_id::text)
        OR (owner_operation.input_snapshot->'scope'->>'kind'='artist'
            AND owner_operation.input_snapshot->'scope'->'artist_release_ids' @> jsonb_build_array(receipt.original_local_release_id::text));
    IF NOT FOUND OR owner_operation.kind <> 'delete_library_v1' OR owner_operation.state <> 'succeeded'
       OR receipt.local_release_id IS NOT NULL OR EXISTS (SELECT 1 FROM public.local_release WHERE id = receipt.original_local_release_id)
       OR authorized_release IS NOT TRUE
       OR NOT (owner_operation.input_snapshot->'scope'->'manual_receipt_request_ids' @> jsonb_build_array(receipt.request_id::text))
       OR jsonb_array_length(owner_operation.input_snapshot->'residual_publication_ids') <> 0 THEN
        RAISE EXCEPTION 'manual matching receipt retirement did not settle with its library deletion';
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: check_publication_operation_owner(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.check_publication_operation_owner(p_operation_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE op public.operation%ROWTYPE;
BEGIN
    SELECT * INTO op FROM public.operation WHERE id=p_operation_id;
    IF NOT FOUND OR op.state NOT IN ('queued','running') THEN RETURN; END IF;
    IF op.kind='publish_track_v1' AND NOT EXISTS (
        SELECT 1 FROM public.track_publication_attempt a
        WHERE a.operation_id=op.id AND a.position_id=(op.input_snapshot->>'position_id')::uuid
          AND a.epoch=(op.input_snapshot->>'output_epoch')::uuid AND a.intent_kind=op.input_snapshot->>'intent_kind'
    ) THEN RAISE EXCEPTION 'active publication operation requires a matching attempt' USING ERRCODE='23514'; END IF;
    IF op.kind='cleanup_publication_sources_v1' AND NOT EXISTS (
        SELECT 1 FROM public.source_cleanup_item i
        WHERE i.operation_id=op.id AND i.position_id=(op.input_snapshot->>'position_id')::uuid
          AND i.epoch=(op.input_snapshot->>'output_epoch')::uuid
    ) THEN RAISE EXCEPTION 'active cleanup operation requires a matching item' USING ERRCODE='23514'; END IF;
    IF op.kind='retry_publication_sources_v1' AND NOT EXISTS (
        SELECT 1 FROM public.source_cleanup_explicit_retry r
        WHERE r.recovery_operation_id=op.id
          AND r.position_id=(op.input_snapshot->>'position_id')::uuid
          AND r.epoch=(op.input_snapshot->>'output_epoch')::uuid
          AND r.original_operation_id=(op.input_snapshot->>'original_operation_id')::uuid
          AND r.original_claim_uuid=(op.input_snapshot->>'original_claim_uuid')::uuid
          AND (SELECT count(*) FROM public.source_cleanup_explicit_retry_item i WHERE i.retry_id=r.id) =
              (SELECT count(*) FROM public.source_cleanup_item i WHERE i.operation_id=r.original_operation_id)
          AND NOT EXISTS (
              SELECT 1 FROM public.source_cleanup_item item
              LEFT JOIN public.source_cleanup_owner owner ON owner.item_id=item.id
              LEFT JOIN public.source_cleanup_explicit_retry_item retry_item
                ON retry_item.item_id=item.id AND retry_item.retry_id=r.id
               AND retry_item.original_operation_id=item.operation_id AND retry_item.owner_uuid=owner.owner_uuid
              WHERE item.operation_id=r.original_operation_id AND retry_item.item_id IS NULL
          )
    ) THEN RAISE EXCEPTION 'active source cleanup retry requires an exact grant' USING ERRCODE='23514'; END IF;
END $$;


--
-- Name: check_publication_operation_owner_trigger(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.check_publication_operation_owner_trigger() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_TABLE_NAME='operation' THEN
        PERFORM public.check_publication_operation_owner(COALESCE(NEW.id,OLD.id));
    ELSE
        IF TG_OP <> 'INSERT' THEN PERFORM public.check_publication_operation_owner(OLD.operation_id); END IF;
        IF TG_OP <> 'DELETE' AND (TG_OP='INSERT' OR NEW.operation_id IS DISTINCT FROM OLD.operation_id) THEN
            PERFORM public.check_publication_operation_owner(NEW.operation_id);
        ELSIF TG_OP <> 'DELETE' THEN PERFORM public.check_publication_operation_owner(NEW.operation_id); END IF;
    END IF;
    RETURN NULL;
END $$;


--
-- Name: check_release_artist_old_parent(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.check_release_artist_old_parent() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' OR NEW.release_id IS DISTINCT FROM OLD.release_id THEN
        PERFORM public.assert_local_release_has_artist(OLD.release_id);
    END IF;
    RETURN NULL;
END
$$;


--
-- Name: check_release_track_old_parent(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.check_release_track_old_parent() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM public.assert_local_release_has_artist(OLD.release_id);
        IF OLD.recording_id IS NOT NULL THEN
            PERFORM public.assert_local_recording_has_release_track(OLD.recording_id);
        END IF;
        RETURN NULL;
    END IF;

    IF NEW.release_id IS DISTINCT FROM OLD.release_id THEN
        PERFORM public.assert_local_release_has_artist(OLD.release_id);
    END IF;
    IF NEW.recording_id IS DISTINCT FROM OLD.recording_id AND OLD.recording_id IS NOT NULL THEN
        PERFORM public.assert_local_recording_has_release_track(OLD.recording_id);
    END IF;
    RETURN NULL;
END
$$;


--
-- Name: check_source_analysis_operation_holds(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.check_source_analysis_operation_holds() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    operation_row operation%ROWTYPE;
    snapshot jsonb;
    affected_operation_id uuid;
    work_hold_count bigint;
    tool_hold_count bigint;
    has_execution boolean;
    retained_failed_publication boolean;
BEGIN
    IF TG_TABLE_NAME = 'operation' THEN
        affected_operation_id := COALESCE(NEW.id, OLD.id);
    ELSE
        affected_operation_id := COALESCE(NEW.operation_id, OLD.operation_id);
    END IF;
    SELECT * INTO operation_row FROM operation WHERE id = affected_operation_id;
    IF NOT FOUND THEN RETURN NULL; END IF;

    SELECT count(*) INTO work_hold_count FROM operation_source_work_hold WHERE operation_id = operation_row.id;
    SELECT count(*) INTO tool_hold_count FROM operation_tool_read_hold WHERE operation_id = operation_row.id;
    SELECT EXISTS(SELECT 1 FROM source_analysis_step WHERE execution_operation_id = operation_row.id) INTO has_execution;
    IF operation_row.tools_read_required IS DISTINCT FROM (tool_hold_count > 0) THEN
        RAISE EXCEPTION 'operation tools_read_required must match its tool read holds';
    END IF;
    IF operation_row.source_analysis_mode IS NULL THEN
        retained_failed_publication := operation_row.kind='publish_track_v1' AND operation_row.state='failed'
            AND EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.operation_id=operation_row.id
                AND a.position_id=(operation_row.input_snapshot->>'position_id')::uuid
                AND a.epoch=(operation_row.input_snapshot->>'output_epoch')::uuid);
        IF work_hold_count <> 0 OR has_execution OR
           (operation_row.state NOT IN ('queued', 'running') AND tool_hold_count <> 0 AND NOT retained_failed_publication) THEN
            RAISE EXCEPTION 'non-analysis operation cannot retain work holds or execution, and terminal operations cannot retain tool holds';
        END IF;
        RETURN NULL;
    END IF;

    snapshot := operation_row.input_snapshot;
    IF operation_row.state IN ('queued', 'running') THEN
        IF snapshot->>'mode' IS DISTINCT FROM operation_row.source_analysis_mode OR
           (snapshot->>'rerun_target')::boolean IS DISTINCT FROM operation_row.rerun_target OR
           (snapshot->>'schema_version')::integer IS DISTINCT FROM 1 OR
           jsonb_typeof(snapshot->'rerun_target') IS DISTINCT FROM 'boolean' THEN
            RAISE EXCEPTION 'active normalized source-analysis operation selectors must match its explicit snapshot';
        END IF;
        IF (operation_row.source_analysis_mode='single_step' AND
            (operation_row.target_work_id IS DISTINCT FROM (snapshot->>'target_work_id')::uuid OR operation_row.target_step IS DISTINCT FROM (snapshot->>'target_step'))) OR
           (operation_row.source_analysis_mode='batch' AND
            ((snapshot->>'target_work_id') IS NOT NULL OR (snapshot->>'target_step') IS NOT NULL)) THEN
            RAISE EXCEPTION 'active normalized source-analysis target must match its snapshot';
        END IF;
        IF jsonb_typeof(snapshot->'work_ids') IS DISTINCT FROM 'array' OR work_hold_count <> jsonb_array_length(snapshot->'work_ids') THEN
            RAISE EXCEPTION 'active normalized source-analysis operation must hold exactly its pinned work items';
        END IF;
        IF operation_row.source_analysis_mode='batch' AND
           (jsonb_array_length(snapshot->'work_ids') <> 1 OR work_hold_count <> 1) THEN
            RAISE EXCEPTION 'active batch source-analysis operation must hold exactly one pinned work item';
        END IF;
        IF EXISTS (
            SELECT 1 FROM jsonb_array_elements_text(snapshot->'work_ids') AS selected(work_id)
            WHERE NOT EXISTS (SELECT 1 FROM operation_source_work_hold h WHERE h.operation_id=operation_row.id AND h.work_id=selected.work_id::uuid)
        ) THEN
            RAISE EXCEPTION 'active normalized source-analysis holds must match the snapshot';
        END IF;
        IF operation_row.source_analysis_mode='single_step' AND NOT EXISTS (
            SELECT 1 FROM jsonb_array_elements_text(snapshot->'work_ids') AS selected(work_id)
            WHERE selected.work_id::uuid=operation_row.target_work_id
        ) THEN
            RAISE EXCEPTION 'active single-step target must be a pinned work item';
        END IF;
        IF (operation_row.source_analysis_mode='batch' AND operation_row.target_source_location_id IS NOT NULL) OR
           EXISTS (
               SELECT 1 FROM operation_source_work_hold h JOIN source_analysis_work w ON w.id=h.work_id
               WHERE h.operation_id=operation_row.id
                 AND (w.source_root_id IS DISTINCT FROM operation_row.target_source_root_id
                      OR (operation_row.target_source_location_id IS NOT NULL AND w.location_id IS DISTINCT FROM operation_row.target_source_location_id))
           ) THEN
            RAISE EXCEPTION 'active source-analysis holds must match operation source selectors';
        END IF;
    ELSE
        IF work_hold_count <> 0 OR tool_hold_count <> 0 OR has_execution THEN
            RAISE EXCEPTION 'terminal normalized source-analysis operation cannot retain holds or execution triples';
        END IF;
    END IF;
    RETURN NULL;
END $$;


--
-- Name: check_source_analysis_step_membership(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.check_source_analysis_step_membership() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    operation_id_value uuid;
    operation_row operation%ROWTYPE;
    work_id_value uuid;
    step_value text;
BEGIN
    IF TG_OP = 'DELETE' THEN
        operation_id_value := OLD.execution_operation_id;
        work_id_value := OLD.work_id;
        step_value := OLD.step;
    ELSE
        operation_id_value := NEW.execution_operation_id;
        work_id_value := NEW.work_id;
        step_value := NEW.step;
    END IF;
    IF operation_id_value IS NULL THEN RETURN NULL; END IF;
    -- A later settlement may clear an exact execution tuple in the same
    -- transaction. Deferred events for its earlier state must not validate an
    -- obsolete NEW tuple against the now-terminal operation.
    IF NOT EXISTS (SELECT 1 FROM source_analysis_step current_step
        WHERE current_step.work_id=work_id_value AND current_step.step=step_value
          AND current_step.execution_operation_id=operation_id_value) THEN
        RETURN NULL;
    END IF;
    SELECT * INTO operation_row FROM operation WHERE id=operation_id_value;
    IF NOT FOUND THEN RAISE EXCEPTION 'source-analysis execution must reference an existing operation'; END IF;
    IF operation_row.source_analysis_mode IS NULL THEN RAISE EXCEPTION 'source-analysis execution must reference a normalized analysis operation'; END IF;
    IF operation_row.state NOT IN ('queued','running') THEN
        IF TG_OP = 'DELETE' THEN RETURN NULL; END IF;
        RAISE EXCEPTION 'terminal source-analysis operation cannot acquire execution';
    END IF;
    IF operation_row.source_analysis_mode='batch' AND operation_row.target_source_location_id IS NOT NULL THEN
        RAISE EXCEPTION 'batch source-analysis execution cannot have a single-location target';
    END IF;
    IF operation_row.source_analysis_mode='single_step' AND operation_row.target_source_location_id IS NULL THEN
        RAISE EXCEPTION 'single-step source-analysis execution requires a location target';
    END IF;
    IF NOT EXISTS (
           SELECT 1 FROM source_analysis_work w WHERE w.id=work_id_value
             AND w.source_root_id=operation_row.target_source_root_id
             AND (operation_row.target_source_location_id IS NULL OR w.location_id=operation_row.target_source_location_id)
       ) OR NOT EXISTS (SELECT 1 FROM operation_source_work_hold WHERE operation_id=operation_id_value AND work_id=work_id_value)
       OR NOT EXISTS (SELECT 1 FROM jsonb_array_elements_text(operation_row.input_snapshot->'work_ids') AS selected(work_id) WHERE selected.work_id::uuid=work_id_value)
       OR (operation_row.source_analysis_mode='single_step' AND (operation_row.target_work_id<>work_id_value OR operation_row.target_step<>step_value)) THEN
        RAISE EXCEPTION 'active source-analysis execution must match its source selectors, pinned work, and step selection';
    END IF;
    IF step_value NOT IN ('sha256','probe','fingerprint','metadata') THEN
        RAISE EXCEPTION 'active source-analysis execution must select a supported step';
    END IF;
    IF operation_row.source_analysis_mode='batch' AND operation_row.target_work_id IS NOT NULL THEN
        RAISE EXCEPTION 'batch source-analysis execution cannot have a single-work target';
    END IF;
    IF operation_row.source_analysis_mode='batch' THEN
        IF jsonb_typeof(operation_row.input_snapshot->'work_ids') IS DISTINCT FROM 'array' OR
           jsonb_array_length(operation_row.input_snapshot->'work_ids') <> 1 OR
           jsonb_typeof(operation_row.input_snapshot->'selected_steps') IS DISTINCT FROM 'array' OR
           jsonb_array_length(operation_row.input_snapshot->'selected_steps') = 0 THEN
            RAISE EXCEPTION 'active batch source-analysis operation requires one work item and explicit selected steps';
        END IF;
        IF EXISTS (
            SELECT 1 FROM jsonb_array_elements(operation_row.input_snapshot->'selected_steps') AS selected(tuple)
            WHERE jsonb_typeof(selected.tuple) IS DISTINCT FROM 'object'
               OR (selected.tuple - 'work_id' - 'step') IS DISTINCT FROM '{}'::jsonb
               OR jsonb_typeof(selected.tuple->'work_id') IS DISTINCT FROM 'string'
               OR jsonb_typeof(selected.tuple->'step') IS DISTINCT FROM 'string'
               OR selected.tuple->>'step' NOT IN ('sha256', 'probe', 'fingerprint', 'metadata')
               OR (selected.tuple->>'work_id')::uuid IS DISTINCT FROM work_id_value
        ) OR
        (SELECT count(*) FROM jsonb_array_elements(operation_row.input_snapshot->'selected_steps')) <>
        (SELECT count(DISTINCT ((selected.tuple->>'work_id')::uuid, selected.tuple->>'step'))
         FROM jsonb_array_elements(operation_row.input_snapshot->'selected_steps') AS selected(tuple)) OR
        NOT EXISTS (
            SELECT 1 FROM jsonb_array_elements(operation_row.input_snapshot->'selected_steps') AS selected(tuple)
            WHERE (selected.tuple->>'work_id')::uuid = work_id_value AND selected.tuple->>'step' = step_value
        ) THEN
            RAISE EXCEPTION 'active source-analysis execution must belong to an exact selected work/step tuple';
        END IF;
    END IF;
    RETURN NULL;
END $$;


--
-- Name: check_source_cleanup_explicit_retry_owner_trigger(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.check_source_cleanup_explicit_retry_owner_trigger() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE op_id uuid;
BEGIN
    IF TG_TABLE_NAME='operation' THEN
        PERFORM public.check_publication_operation_owner(COALESCE(NEW.id,OLD.id));
    ELSIF TG_TABLE_NAME='source_cleanup_explicit_retry' THEN
        IF TG_OP <> 'INSERT' THEN PERFORM public.check_publication_operation_owner(OLD.recovery_operation_id); END IF;
        IF TG_OP <> 'DELETE' THEN PERFORM public.check_publication_operation_owner(NEW.recovery_operation_id); END IF;
    ELSE
        SELECT recovery_operation_id INTO op_id FROM public.source_cleanup_explicit_retry WHERE id=COALESCE(NEW.retry_id,OLD.retry_id);
        IF op_id IS NOT NULL THEN PERFORM public.check_publication_operation_owner(op_id); END IF;
    END IF;
    RETURN NULL;
END $$;


--
-- Name: check_source_cleanup_recovery_coverage(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.check_source_cleanup_recovery_coverage() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE op_id uuid;
        state_row public.source_cleanup_recovery_state%ROWTYPE;
        grant_count integer;
        op_state text;
BEGIN
   IF TG_OP='DELETE' THEN op_id:=OLD.original_operation_id; ELSE op_id:=NEW.original_operation_id; END IF;
    SELECT * INTO state_row FROM public.source_cleanup_recovery_state WHERE original_operation_id=op_id;
    IF NOT FOUND THEN
      IF EXISTS (SELECT 1 FROM public.source_cleanup_root_abandonment
          WHERE original_operation_id=op_id AND transaction_id=pg_current_xact_id()) THEN
        PERFORM public.assert_source_cleanup_root_abandonment_retired(op_id);
        RETURN NULL;
      END IF;
      IF EXISTS (SELECT 1 FROM public.source_cleanup_explicit_retry WHERE original_operation_id=op_id AND frontier_revision IS NOT NULL) THEN
       RAISE EXCEPTION 'source cleanup grant cannot pin a missing current frontier' USING ERRCODE='23514';
      END IF;
     IF EXISTS (SELECT 1 FROM public.source_cleanup_recovery_item WHERE original_operation_id=op_id)
        OR EXISTS (SELECT 1 FROM public.source_cleanup_recovery_state WHERE original_operation_id=op_id) THEN
       RAISE EXCEPTION 'source cleanup frontier retirement is incomplete' USING ERRCODE='23514';
      END IF;
      IF TG_TABLE_NAME='source_cleanup_explicit_retry' THEN
        IF TG_OP='DELETE' THEN
          IF OLD.frontier_revision IS NULL THEN RETURN NULL; END IF;
        ELSE
          IF NEW.frontier_revision IS NULL THEN RETURN NULL; END IF;
        END IF;
      END IF;
      SELECT state INTO op_state FROM public.operation WHERE id=op_id;
     IF op_state IS DISTINCT FROM 'succeeded' THEN
       RAISE EXCEPTION 'source cleanup frontier can only retire with successful original settlement' USING ERRCODE='23514';
     END IF;
     RETURN NULL;
   END IF;
   SELECT count(*) INTO grant_count FROM public.source_cleanup_explicit_retry WHERE original_operation_id=op_id;
   IF grant_count<>1 OR EXISTS (SELECT 1 FROM public.source_cleanup_explicit_retry WHERE original_operation_id=op_id
       AND (frontier_revision IS NULL OR frontier_revision IS DISTINCT FROM state_row.revision)) THEN
     RAISE EXCEPTION 'current source cleanup frontier must be pinned by its exact grant revision' USING ERRCODE='23514';
   END IF;
   IF (SELECT count(*) FROM public.source_cleanup_item WHERE operation_id=op_id)=0
      OR (SELECT count(*) FROM public.source_cleanup_recovery_item WHERE original_operation_id=op_id)
         <>(SELECT count(*) FROM public.source_cleanup_item WHERE operation_id=op_id)
      OR EXISTS (SELECT 1 FROM public.source_cleanup_item i LEFT JOIN public.source_cleanup_recovery_item r
         ON r.original_operation_id=i.operation_id AND r.item_id=i.id
         WHERE i.operation_id=op_id AND r.item_id IS NULL)
      OR EXISTS (SELECT 1 FROM public.source_cleanup_recovery_item r
          WHERE r.original_operation_id=op_id AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(state_row.proof->'folded_items') AS f(value)
             WHERE f.value=to_jsonb(r))) THEN
     RAISE EXCEPTION 'source cleanup recovery frontier must exactly cover and match its folded proof' USING ERRCODE='23514';
   END IF;
   RETURN NULL;
END $$;


--
-- Name: check_source_cleanup_root_abandonment_retired(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.check_source_cleanup_root_abandonment_retired() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM public.assert_source_cleanup_root_abandonment_retired(NEW.original_operation_id);
    RETURN NULL;
END $$;


--
-- Name: compute_source_cleanup_frontier_transfer_proof(uuid, uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.compute_source_cleanup_frontier_transfer_proof(p_original_operation_id uuid, p_recovery_operation_id uuid) RETURNS jsonb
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


--
-- Name: derive_musicbrainz_binding_identity(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.derive_musicbrainz_binding_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    CASE TG_TABLE_NAME
        WHEN 'provider_local_artist' THEN
            SELECT a.binding_provider_key INTO NEW.binding_provider_key
            FROM public.provider_artist a
            WHERE (a.provider_id, a.id) = (NEW.provider_id, NEW.provider_artist_id);
        WHEN 'provider_local_release' THEN
            SELECT r.binding_provider_key INTO NEW.binding_provider_key
            FROM public.provider_release r
            WHERE (r.provider_id, r.id) = (NEW.provider_id, NEW.provider_release_id);
        WHEN 'provider_local_recording' THEN
            SELECT r.binding_provider_key INTO NEW.binding_provider_key
            FROM public.provider_recording r
            WHERE (r.provider_id, r.id) = (NEW.provider_id, NEW.provider_recording_id);
        WHEN 'provider_local_track' THEN
            -- The release owns the track binding's eligibility, not the recording.
            SELECT t.release_id, r.binding_provider_key INTO NEW.binding_release_id, NEW.binding_provider_key
            FROM public.provider_release_track t
            JOIN public.provider_release r ON (r.provider_id, r.id) = (t.provider_id, t.release_id)
            WHERE (t.provider_id, t.id) = (NEW.provider_id, NEW.provider_track_id);
    END CASE;
    RETURN NEW;
END;
$$;


--
-- Name: ensure_release_medium_for_track(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.ensure_release_medium_for_track() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO release_medium (release_id, medium)
    VALUES (NEW.release_id, NEW.medium)
    ON CONFLICT (release_id, medium) DO NOTHING;
    RETURN NEW;
END;
$$;


--
-- Name: finish_source_cleanup_frontier_transfer_proof(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.finish_source_cleanup_frontier_transfer_proof() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM public.source_cleanup_recovery_state s
      JOIN public.source_cleanup_explicit_retry g ON g.original_operation_id=s.original_operation_id
        AND g.frontier_revision=s.revision
      WHERE s.original_operation_id=NEW.original_operation_id AND s.returned_recovery_operation_id=NEW.recovery_operation_id
        AND g.recovery_operation_id<>s.returned_recovery_operation_id
        AND s.proof=NEW.proof) THEN
    RAISE EXCEPTION 'source cleanup transfer proof was not consumed by its current pinned frontier' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM public.source_cleanup_recovery_item i
      WHERE i.original_operation_id=NEW.original_operation_id)
      OR EXISTS (SELECT 1 FROM jsonb_array_elements(NEW.proof->'folded_items') AS f(value)
        WHERE NOT EXISTS (SELECT 1 FROM public.source_cleanup_recovery_item i
          WHERE i.original_operation_id=NEW.original_operation_id AND to_jsonb(i)=f.value)) THEN
    RAISE EXCEPTION 'source cleanup transfer proof did not produce its complete folded frontier' USING ERRCODE='23514';
  END IF;
  DELETE FROM public.source_cleanup_frontier_transfer_proof WHERE transaction_id=NEW.transaction_id
    AND original_operation_id=NEW.original_operation_id AND recovery_operation_id=NEW.recovery_operation_id;
  RETURN NULL;
END $$;


--
-- Name: guard_library_deletion_operation_update(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.guard_library_deletion_operation_update() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.kind <> 'delete_library_v1' THEN
        RETURN NEW;
    END IF;
    IF NEW.kind <> OLD.kind
       OR NEW.input_snapshot->'scope' IS DISTINCT FROM OLD.input_snapshot->'scope'
       OR NEW.input_snapshot->'dependencies' IS DISTINCT FROM OLD.input_snapshot->'dependencies'
       OR NEW.input_snapshot->'ownership_witnesses' IS DISTINCT FROM OLD.input_snapshot->'ownership_witnesses'
       OR NEW.input_snapshot->>'scope_digest' IS DISTINCT FROM OLD.input_snapshot->>'scope_digest'
       OR NEW.input_snapshot->>'confirmation_digest' IS DISTINCT FROM OLD.input_snapshot->>'confirmation_digest'
       OR NEW.input_snapshot->>'schema_version' IS DISTINCT FROM OLD.input_snapshot->>'schema_version'
       OR NOT ((OLD.input_snapshot->'residual_publication_ids') @> (NEW.input_snapshot->'residual_publication_ids')) THEN
        RAISE EXCEPTION 'library deletion confirmation and residual scope are immutable except for settlement';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: guard_manual_matching_receipt_retirement(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.guard_manual_matching_receipt_retirement() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    owner_operation public.operation%ROWTYPE;
    authorized_release boolean;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.local_release_id IS NULL THEN
            RAISE EXCEPTION 'manual matching receipt must initially reference a live release';
        END IF;
        NEW.original_local_release_id := NEW.local_release_id;
        NEW.retired_by_operation_id := NULL;
        RETURN NEW;
    END IF;

    IF (to_jsonb(NEW) - ARRAY['local_release_id','retired_by_operation_id','updated_at'])
       IS DISTINCT FROM (to_jsonb(OLD) - ARRAY['local_release_id','retired_by_operation_id','updated_at']) THEN
        RAISE EXCEPTION 'manual matching receipt proof is immutable';
    END IF;
    IF OLD.local_release_id IS NULL OR OLD.retired_by_operation_id IS NOT NULL
       OR NEW.local_release_id IS NOT NULL OR NEW.retired_by_operation_id IS NULL THEN
        RAISE EXCEPTION 'manual matching receipt can only be retired once';
    END IF;

    SELECT * INTO owner_operation
    FROM public.operation
    WHERE id = NEW.retired_by_operation_id
    FOR UPDATE;
    IF NOT FOUND OR owner_operation.kind <> 'delete_library_v1' OR owner_operation.state <> 'running'
       OR owner_operation.river_job_id IS NULL
       OR jsonb_array_length(owner_operation.input_snapshot->'residual_publication_ids') <> 0 THEN
        RAISE EXCEPTION 'manual matching receipt retirement lacks current library-deletion authority';
    END IF;
    authorized_release :=
        (owner_operation.input_snapshot->'scope'->>'kind'='release'
         AND owner_operation.input_snapshot->'scope'->>'release_id'=OLD.original_local_release_id::text)
        OR (owner_operation.input_snapshot->'scope'->>'kind'='artist'
            AND owner_operation.input_snapshot->'scope'->'artist_release_ids' @> jsonb_build_array(OLD.original_local_release_id::text));
    IF authorized_release IS NOT TRUE
       OR NOT (owner_operation.input_snapshot->'scope'->'manual_receipt_request_ids' @> jsonb_build_array(OLD.request_id::text)) THEN
        RAISE EXCEPTION 'manual matching receipt retirement lacks current library-deletion authority';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: guard_matching_artist_response(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.guard_matching_artist_response() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    child_attempt integer;
    child_state text;
    delivery jsonb;
BEGIN
    IF OLD.accepted_artist_response IS NULL THEN
        RETURN NEW;
    END IF;
    IF NEW.parent_run_id IS NOT DISTINCT FROM OLD.parent_run_id
        AND NEW.request_id IS NOT DISTINCT FROM OLD.request_id
        AND NEW.accepted_artist_response IS NOT DISTINCT FROM OLD.accepted_artist_response THEN
        RETURN NEW;
    END IF;

    -- Only the frozen owner of a mandatory search can retire old evidence.
    -- Other artist responses and settled successes stay immutable.
    IF NEW.parent_run_id = OLD.parent_run_id AND NEW.request_id = OLD.request_id
        AND NEW.cache_key = OLD.cache_key AND NEW.terminal_outcome IS NULL THEN
        SELECT child.attempt, child.state INTO child_attempt, child_state
        FROM public.operation child
        JOIN public.matching_acquisition acquisition ON acquisition.run_id=OLD.parent_run_id
        WHERE child.id=OLD.request_id AND child.mandatory_artist_search
            AND acquisition.intent->'initial_provider_inputs'->0->>'operation_id'=child.id::text;
        IF FOUND THEN
            delivery := jsonb_build_object('operation_id', OLD.request_id, 'attempt', child_attempt);
            IF OLD.accepted_artist_response->'search_delivery' IS DISTINCT FROM delivery AND (
                (OLD.terminal_outcome='failed' AND child_state='queued' AND NEW.accepted_artist_response IS NULL)
                OR (OLD.terminal_outcome IS NULL AND child_state='running'
                    AND NEW.accepted_artist_response->'search_delivery'=delivery)
            ) THEN
                RETURN NEW;
            END IF;
        END IF;
    END IF;
    RAISE EXCEPTION 'accepted artist matching response is immutable';
END;
$$;


--
-- Name: guard_matching_local_recheck_incumbent(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.guard_matching_local_recheck_incumbent() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id
       OR NEW.local_apply_operation_id IS DISTINCT FROM OLD.local_apply_operation_id
       OR NEW.incumbent_snapshot IS DISTINCT FROM OLD.incumbent_snapshot THEN
        RAISE EXCEPTION 'matching Local recheck incumbent evidence is immutable';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: guard_matching_local_recheck_publication(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.guard_matching_local_recheck_publication() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.operation_id IS DISTINCT FROM OLD.operation_id
       OR NEW.recheck_id IS DISTINCT FROM OLD.recheck_id
       OR NEW.output_epoch IS DISTINCT FROM OLD.output_epoch
       OR NEW.position_id IS DISTINCT FROM OLD.position_id
       OR NEW.candidate_generation IS DISTINCT FROM OLD.candidate_generation
       OR NEW.predecessor_position_id IS DISTINCT FROM OLD.predecessor_position_id
       OR NEW.predecessor_generation IS DISTINCT FROM OLD.predecessor_generation
       OR NEW.predecessor_claim_id IS DISTINCT FROM OLD.predecessor_claim_id
       OR NEW.same_path IS DISTINCT FROM OLD.same_path
       OR NEW.predecessor_snapshot IS DISTINCT FROM OLD.predecessor_snapshot
       OR (OLD.committed_at IS NOT NULL
           AND (NEW.committed_at IS DISTINCT FROM OLD.committed_at
                OR NEW.candidate_payload_sha256 IS DISTINCT FROM OLD.candidate_payload_sha256)) THEN
        RAISE EXCEPTION 'matching Local recheck publication membership is immutable';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: invalidate_artist_search(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.invalidate_artist_search() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    runs uuid[];
    groups uuid[];
    works uuid[];
    variants uuid[];
    locations uuid[];
BEGIN
    CASE TG_TABLE_NAME
    WHEN 'matching_acquisition' THEN
        IF TG_OP <> 'DELETE' AND NEW.intent_version=2 AND NEW.current_phase='admitted' THEN
            INSERT INTO public.artist_search_revision(run_id) VALUES (NEW.run_id)
            ON CONFLICT (run_id) DO NOTHING;
        END IF;
        runs := ARRAY[OLD.run_id,NEW.run_id];
    WHEN 'matching_run' THEN runs := ARRAY[OLD.id];
    WHEN 'matching_delivery','matching_run_target','matching_acquisition_phase' THEN
        runs := ARRAY[OLD.run_id,NEW.run_id];
    WHEN 'matching_provider_dependency' THEN runs := ARRAY[OLD.parent_run_id,NEW.parent_run_id];
    WHEN 'operation' THEN
        SELECT array_agg(id) INTO runs FROM public.matching_run WHERE operation_id=OLD.id;
    WHEN 'incoming_group' THEN groups := ARRAY[OLD.id,NEW.id];
    WHEN 'incoming_matching_generation','incoming_group_matching_authority',
         'incoming_group_member','incoming_group_member_location' THEN
        groups := ARRAY[OLD.group_id,NEW.group_id];
    WHEN 'source_root' THEN
        SELECT array_agg(DISTINCT group_id) INTO groups FROM public.incoming_group_member_location
        WHERE source_root_id=OLD.id;
    WHEN 'source_location' THEN locations := ARRAY[OLD.id,NEW.id];
    WHEN 'source_analysis_work' THEN
        locations := ARRAY[OLD.current_location_id,NEW.current_location_id];
        works := ARRAY[OLD.id,NEW.id];
    WHEN 'source_analysis_step','source_work_variant_identity' THEN works := ARRAY[OLD.work_id,NEW.work_id];
    WHEN 'track_source' THEN variants := ARRAY[OLD.media_variant_id,NEW.media_variant_id];
    WHEN 'media_variant' THEN
        variants := ARRAY[OLD.id];
        SELECT array_agg(work_id) INTO works FROM public.source_analysis_step
        WHERE success_probe_variant_id=OLD.id OR success_sha_variant_id=OLD.id;
    WHEN 'media_metadata_result' THEN
        SELECT array_agg(work_id) INTO works FROM public.source_analysis_step WHERE success_metadata_result_id=OLD.id;
    WHEN 'media_fingerprint_result' THEN
        SELECT array_agg(work_id) INTO works FROM public.source_analysis_step WHERE success_fingerprint_result_id=OLD.id;
    WHEN 'provider_source' THEN
        SELECT array_agg(r.id) INTO runs FROM public.artist_search_revision v
        JOIN public.matching_run r ON r.id=v.run_id WHERE r.provider_source_id=OLD.id;
    WHEN 'provider' THEN
        IF OLD.code IS NOT DISTINCT FROM NEW.code THEN RETURN NULL; END IF;
        SELECT array_agg(r.id) INTO runs FROM public.artist_search_revision v
        JOIN public.matching_run r ON r.id=v.run_id
        JOIN public.provider_source s ON s.id=r.provider_source_id WHERE s.provider_id=OLD.id;
    WHEN 'app_setting' THEN
        IF TG_OP='UPDATE' AND (OLD.setting_name,OLD.setting_value) IS NOT DISTINCT FROM
            (NEW.setting_name,NEW.setting_value) THEN RETURN NULL; END IF;
        IF NOT (ARRAY[OLD.setting_name,NEW.setting_name] &&
            ARRAY['musicbrainz_config_identity','musicbrainz_mode','musicbrainz_base_url']) THEN RETURN NULL; END IF;
        SELECT array_agg(run_id) INTO runs FROM public.artist_search_revision;
    END CASE;
    IF variants IS NOT NULL THEN
        SELECT works || array_agg(work_id) INTO works FROM public.source_work_variant_identity
        WHERE media_variant_id=ANY(variants);
    END IF;
    IF works IS NOT NULL THEN
        SELECT locations || array_agg(current_location_id) INTO locations FROM public.source_analysis_work WHERE id=ANY(works);
        SELECT array_agg(DISTINCT group_id) INTO groups FROM public.incoming_group_member_location WHERE work_id=ANY(works);
    END IF;
    IF locations IS NOT NULL THEN
        SELECT groups || array_agg(DISTINCT group_id) INTO groups FROM public.incoming_group_member_location
        WHERE location_id=ANY(locations);
    END IF;
    IF groups IS NOT NULL THEN
        SELECT array_agg(current_run_id) INTO runs FROM public.incoming_matching_generation WHERE group_id=ANY(groups);
    END IF;
    IF TG_TABLE_NAME='incoming_matching_generation' THEN
        runs := runs || ARRAY[OLD.current_run_id,NEW.current_run_id];
    END IF;
    IF runs IS NOT NULL THEN
        UPDATE public.artist_search_revision v
        SET base_revision=CASE WHEN last_writer=pg_current_xact_id() THEN base_revision ELSE revision END,
            last_writer=pg_current_xact_id(), revision=revision+1
        WHERE v.run_id=ANY(runs);
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: invalidate_musicbrainz_source_evidence(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.invalidate_musicbrainz_source_evidence() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    sources uuid[];
BEGIN
    IF TG_TABLE_NAME = 'app_setting' THEN
        IF TG_OP = 'UPDATE' AND (OLD.setting_name,OLD.setting_value) IS NOT DISTINCT FROM
            (NEW.setting_name,NEW.setting_value) THEN RETURN NULL; END IF;
        IF TG_OP <> 'INSERT' AND OLD.setting_name = 'musicbrainz_config_identity' THEN
            SELECT array_agg(id) INTO sources FROM public.provider_source
                WHERE configuration_identity = OLD.setting_value;
        END IF;
        IF TG_OP <> 'DELETE' AND NEW.setting_name = 'musicbrainz_config_identity' THEN
            SELECT sources || array_agg(id) INTO sources FROM public.provider_source
                WHERE configuration_identity = NEW.setting_value;
        END IF;
    ELSIF TG_TABLE_NAME = 'provider_source' THEN
        IF TG_OP = 'UPDATE' AND (OLD.id,OLD.provider_id,OLD.namespace,OLD.endpoint,OLD.configuration_identity)
            IS NOT DISTINCT FROM (NEW.id,NEW.provider_id,NEW.namespace,NEW.endpoint,NEW.configuration_identity)
            THEN RETURN NULL; END IF;
        sources := ARRAY[OLD.id];
    ELSE
        IF OLD.code <> 'musicbrainz' OR OLD.code = NEW.code THEN RETURN NULL; END IF;
        SELECT array_agg(id) INTO sources FROM public.provider_source WHERE provider_id=OLD.id;
    END IF;
    IF sources IS NOT NULL THEN
        UPDATE public.musicbrainz_evidence_revision
        SET base_revision=CASE WHEN last_writer=pg_current_xact_id() THEN base_revision ELSE revision END,
            last_writer=pg_current_xact_id(), revision=nextval('public.catalog_edge_revision_seq')
        WHERE provider_source_id=ANY(sources);
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: is_musicbrainz_evidence_provider(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.is_musicbrainz_evidence_provider(evidence_provider_id uuid) RETURNS boolean
    LANGUAGE sql
    AS $_$
    SELECT EXISTS (SELECT 1 FROM public.provider WHERE id = $1 AND code = 'musicbrainz');
$_$;


--
-- Name: maintain_catalog_edge_revision_owner(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.maintain_catalog_edge_revision_owner() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    initial_revision bigint;
BEGIN
    IF TG_OP = 'TRUNCATE' THEN
        DELETE FROM public.catalog_edge_revision WHERE scope = TG_ARGV[0];
        RETURN NULL;
    END IF;
    IF TG_OP <> 'INSERT' THEN
        DELETE FROM public.catalog_edge_revision WHERE scope = TG_ARGV[0] AND owner_id = OLD.id;
    END IF;
    IF TG_OP <> 'DELETE' THEN
        initial_revision := nextval('public.catalog_edge_revision_seq');
        INSERT INTO public.catalog_edge_revision (scope, owner_id, revision, base_revision)
        VALUES (TG_ARGV[0], NEW.id, initial_revision, initial_revision);
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: maintain_musicbrainz_alias_eligibility(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.maintain_musicbrainz_alias_eligibility() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        UPDATE public.musicbrainz_binding_eligibility
        SET bindable = true
        WHERE (provider_id, entity_kind, provider_key, bindable) =
              (OLD.provider_id, OLD.entity_kind, OLD.old_provider_key, false);
        -- The provider's own cascading delete can already have removed the identity.
        IF NOT FOUND AND EXISTS (SELECT 1 FROM public.provider WHERE id = OLD.provider_id) THEN
            RAISE foreign_key_violation USING CONSTRAINT = 'musicbrainz_alias_old_retired_fk',
                MESSAGE = 'deleted MusicBrainz alias had no retired identity';
        END IF;
        RETURN NULL;
    END IF;

    IF TG_OP = 'UPDATE' THEN
        IF (NEW.provider_id, NEW.entity_kind, NEW.old_mbid) IS DISTINCT FROM
           (OLD.provider_id, OLD.entity_kind, OLD.old_mbid) THEN
            RAISE check_violation USING MESSAGE = 'a MusicBrainz alias source identity is immutable';
        END IF;
        IF NEW.target_mbid = OLD.target_mbid THEN
            RETURN NULL;
        END IF;
    END IF;

    PERFORM public.provision_musicbrainz_binding_identity(NEW.provider_id, NEW.entity_kind, NEW.target_provider_key);
    IF TG_OP = 'INSERT' THEN
        -- Called after the real INSERT (not ON CONFLICT DO NOTHING) and after
        -- the caller has moved exact old bindings and flattened incoming aliases.
        INSERT INTO public.musicbrainz_binding_eligibility (provider_id, entity_kind, provider_key, bindable)
        SELECT NEW.provider_id, NEW.entity_kind, NEW.old_provider_key, false
        WHERE NOT EXISTS (
            SELECT 1 FROM public.musicbrainz_binding_eligibility
            WHERE (provider_id, entity_kind, provider_key) = (NEW.provider_id, NEW.entity_kind, NEW.old_provider_key)
        )
        ON CONFLICT (provider_id, entity_kind, provider_key) DO NOTHING;
        IF FOUND THEN
            RETURN NULL;
        END IF;

        -- The FKs reject this change if either kind of reference still exists,
        -- including references won by concurrent writers.
        UPDATE public.musicbrainz_binding_eligibility
        SET bindable = false
        WHERE (provider_id, entity_kind, provider_key, bindable) =
              (NEW.provider_id, NEW.entity_kind, NEW.old_provider_key, true);
        IF NOT FOUND THEN
            RAISE foreign_key_violation USING CONSTRAINT = 'musicbrainz_alias_old_retired_fk',
                MESSAGE = 'MusicBrainz alias source identity was not bindable';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: matching_run_retirement_is_authorized(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.matching_run_retirement_is_authorized(target_run uuid) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
    SELECT EXISTS (SELECT 1 FROM matching_run_retirement_authorization
                    WHERE run_id = target_run AND transaction_id = pg_current_xact_id())
$$;


--
-- Name: musicbrainz_graph_registry_key(uuid, text, uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.musicbrainz_graph_registry_key(identity_provider uuid, kind text, entity_id uuid) RETURNS text
    LANGUAGE sql STABLE
    AS $$
    SELECT binding_provider_key FROM public.provider_artist
    WHERE kind = 'artist' AND (provider_id, id) = (identity_provider, entity_id)
    UNION ALL
    SELECT binding_provider_key FROM public.provider_recording
    WHERE kind = 'recording' AND (provider_id, id) = (identity_provider, entity_id);
$$;


--
-- Name: notify_app_setting_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_app_setting_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.setting_value IS NOT DISTINCT FROM NEW.setting_value THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF OLD.setting_name IN ('output_directory', 'musicbrainz_mode', 'musicbrainz_base_url', 'musicbrainz_config_identity') THEN
            PERFORM public.notify_data_change('library-list');
        END IF;
        RETURN OLD;
    END IF;
    IF NEW.setting_name IN ('output_directory', 'musicbrainz_mode', 'musicbrainz_base_url', 'musicbrainz_config_identity') THEN
        PERFORM public.notify_data_change('library-list');
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: notify_data_change(text, uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_data_change(p_scope text, p_id uuid DEFAULT NULL::uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF p_id IS NULL THEN
        PERFORM pg_notify('melotrove_data_changed', jsonb_build_object('scope', p_scope)::text);
    ELSE
        PERFORM pg_notify('melotrove_data_changed', jsonb_build_object('scope', p_scope, 'id', p_id)::text);
    END IF;
END;
$$;


--
-- Name: notify_incoming_group(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_incoming_group(p_group_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF p_group_id IS NULL THEN
        RETURN;
    END IF;
    PERFORM public.notify_data_change('incoming-group', p_group_id);
    PERFORM public.notify_data_change('incoming-list');
    PERFORM public.notify_data_change('incoming-count');
END;
$$;


--
-- Name: notify_incoming_group_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_incoming_group_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.manual IS NOT DISTINCT FROM NEW.manual
           AND OLD.revision IS NOT DISTINCT FROM NEW.revision
           AND OLD.diagnostics IS NOT DISTINCT FROM NEW.diagnostics THEN
            RETURN NEW;
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_incoming_group(OLD.id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_incoming_group(NEW.id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_incoming_group_detail(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_incoming_group_detail(p_group_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF p_group_id IS NULL THEN
        RETURN;
    END IF;
    PERFORM public.notify_data_change('incoming-group', p_group_id);
END;
$$;


--
-- Name: notify_incoming_group_matching_authority_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_incoming_group_matching_authority_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.mode IS NOT DISTINCT FROM NEW.mode
           AND OLD.revision IS NOT DISTINCT FROM NEW.revision THEN
            RETURN NEW;
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_incoming_group_detail(OLD.group_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_incoming_group_detail(NEW.group_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_incoming_group_member_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_incoming_group_member_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.ready IS NOT DISTINCT FROM NEW.ready THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_incoming_group(OLD.group_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_incoming_group(NEW.group_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_incoming_grouping_state_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_incoming_grouping_state_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'INSERT' THEN
        RETURN NEW;
    END IF;
    IF OLD.revision IS NOT DISTINCT FROM NEW.revision THEN
        RETURN NEW;
    END IF;
    -- Invalidation only marks the projection stale. A published regroup advances
    -- the draft fence even when no group row changed, so revalidate the list
    -- without rescanning groups or the count.
    IF NEW.needs_refresh IS TRUE THEN
        RETURN NEW;
    END IF;
    PERFORM public.notify_data_change('incoming-list');
    RETURN NEW;
END;
$$;


--
-- Name: notify_incoming_match_evaluation_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_incoming_match_evaluation_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.group_id IS NOT DISTINCT FROM NEW.group_id
           AND OLD.group_revision IS NOT DISTINCT FROM NEW.group_revision
           AND OLD.groups_revision IS NOT DISTINCT FROM NEW.groups_revision
           AND OLD.grouping_epoch IS NOT DISTINCT FROM NEW.grouping_epoch
           AND OLD.evaluation_revision IS NOT DISTINCT FROM NEW.evaluation_revision
           AND OLD.evaluation_evidence IS NOT DISTINCT FROM NEW.evaluation_evidence
           AND OLD.matching_authority_mode IS NOT DISTINCT FROM NEW.matching_authority_mode
           AND OLD.matching_authority_revision IS NOT DISTINCT FROM NEW.matching_authority_revision
           AND OLD.provider_snapshot_revision IS NOT DISTINCT FROM NEW.provider_snapshot_revision
           AND OLD.target_run_id IS NOT DISTINCT FROM NEW.target_run_id
           AND OLD.target_capture_digest IS NOT DISTINCT FROM NEW.target_capture_digest THEN
            RETURN NEW;
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_incoming_group_detail(OLD.group_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_incoming_group_detail(NEW.group_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_incoming_match_evaluation_location_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_incoming_match_evaluation_location_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_incoming_group_detail(OLD.group_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_incoming_group_detail(NEW.group_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_incoming_match_evaluation_member_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_incoming_match_evaluation_member_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_incoming_group_detail(OLD.group_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_incoming_group_detail(NEW.group_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_incoming_media_variant(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_incoming_media_variant(p_media_variant_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    group_id uuid;
BEGIN
    IF p_media_variant_id IS NULL THEN
        RETURN;
    END IF;
    FOR group_id IN
        SELECT DISTINCT location.group_id
        FROM public.source_work_variant_identity variant_identity
        JOIN public.incoming_group_member_location location
          ON location.work_id = variant_identity.work_id
        WHERE variant_identity.media_variant_id = p_media_variant_id
    LOOP
        PERFORM public.notify_incoming_group(group_id);
    END LOOP;
END;
$$;


--
-- Name: notify_incoming_media_variant_detail(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_incoming_media_variant_detail(p_media_variant_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    group_id uuid;
BEGIN
    IF p_media_variant_id IS NULL THEN
        RETURN;
    END IF;
    FOR group_id IN
        SELECT DISTINCT location.group_id
        FROM public.source_work_variant_identity variant_identity
        JOIN public.incoming_group_member_location location
          ON location.work_id = variant_identity.work_id
        WHERE variant_identity.media_variant_id = p_media_variant_id
    LOOP
        PERFORM public.notify_incoming_group_detail(group_id);
    END LOOP;
END;
$$;


--
-- Name: notify_incoming_metadata_result(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_incoming_metadata_result(p_result_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    group_id uuid;
    found boolean := false;
BEGIN
    IF p_result_id IS NULL THEN
        RETURN;
    END IF;
    FOR group_id IN
        SELECT DISTINCT location.group_id
        FROM public.source_analysis_step step
        JOIN public.incoming_group_member_location location
          ON location.work_id = step.work_id
        WHERE step.step = 'metadata'
          AND step.success_metadata_result_id = p_result_id
    LOOP
        found := true;
        PERFORM public.notify_incoming_group_detail(group_id);
    END LOOP;
    IF found THEN
        PERFORM public.notify_data_change('incoming-list');
    END IF;
END;
$$;


--
-- Name: notify_incoming_work(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_incoming_work(p_work_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    group_id uuid;
BEGIN
    IF p_work_id IS NULL THEN
        RETURN;
    END IF;
    FOR group_id IN
        SELECT DISTINCT location.group_id
        FROM public.incoming_group_member_location location
        WHERE location.work_id = p_work_id
    LOOP
        PERFORM public.notify_incoming_group(group_id);
    END LOOP;
END;
$$;


--
-- Name: notify_library_artist_mbid(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_library_artist_mbid(p_artist_mbid uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    local_artist_id uuid;
BEGIN
    IF p_artist_mbid IS NULL THEN
        RETURN;
    END IF;
    FOR local_artist_id IN
        SELECT DISTINCT binding.local_artist_id
        FROM public.provider_artist provider_artist_row
        JOIN public.provider_local_artist binding
          ON binding.provider_id = provider_artist_row.provider_id
         AND binding.provider_artist_id = provider_artist_row.id
        WHERE lower(provider_artist_row.provider_key) = lower(p_artist_mbid::text)
    LOOP
        PERFORM public.notify_data_change('library-artist', local_artist_id);
    END LOOP;
END;
$$;


--
-- Name: notify_library_artist_photo_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_library_artist_photo_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.config_identity IS NOT DISTINCT FROM NEW.config_identity
           AND OLD.artist_mbid IS NOT DISTINCT FROM NEW.artist_mbid
           AND OLD.image_url IS NOT DISTINCT FROM NEW.image_url
           AND OLD.source_url IS NOT DISTINCT FROM NEW.source_url
           AND OLD.author IS NOT DISTINCT FROM NEW.author
           AND OLD.license IS NOT DISTINCT FROM NEW.license
           AND OLD.license_url IS NOT DISTINCT FROM NEW.license_url
           AND OLD.image_sha256 IS NOT DISTINCT FROM NEW.image_sha256
           AND OLD.image_size_bytes IS NOT DISTINCT FROM NEW.image_size_bytes
           AND OLD.image_width IS NOT DISTINCT FROM NEW.image_width
           AND OLD.image_height IS NOT DISTINCT FROM NEW.image_height
           AND OLD.original_sha256 IS NOT DISTINCT FROM NEW.original_sha256
           AND OLD.original_size_bytes IS NOT DISTINCT FROM NEW.original_size_bytes
           AND OLD.fetched_at IS NOT DISTINCT FROM NEW.fetched_at THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_artist_mbid(OLD.artist_mbid);
        RETURN OLD;
    END IF;
    PERFORM public.notify_library_artist_mbid(NEW.artist_mbid);
    RETURN NEW;
END;
$$;


--
-- Name: notify_library_media_variant(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_library_media_variant(p_media_variant_id uuid) RETURNS boolean
    LANGUAGE plpgsql
    AS $$
DECLARE
    track_id uuid;
    linked boolean := false;
BEGIN
    IF p_media_variant_id IS NULL THEN
        RETURN false;
    END IF;
    FOR track_id IN
        SELECT DISTINCT association.track_id
        FROM public.track_source association
        WHERE association.media_variant_id = p_media_variant_id
    LOOP
        linked := true;
        PERFORM public.notify_library_track(track_id);
    END LOOP;
    RETURN linked;
END;
$$;


--
-- Name: notify_library_provider_artist(uuid, uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_library_provider_artist(p_provider_id uuid, p_provider_artist_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    local_artist_id uuid;
BEGIN
    IF p_provider_id IS NULL OR p_provider_artist_id IS NULL THEN
        RETURN;
    END IF;
    FOR local_artist_id IN
        SELECT DISTINCT binding.local_artist_id
        FROM public.provider_local_artist binding
        WHERE binding.provider_id = p_provider_id
          AND binding.provider_artist_id = p_provider_artist_id
    LOOP
        PERFORM public.notify_data_change('library-artist', local_artist_id);
    END LOOP;
END;
$$;


--
-- Name: notify_library_provider_recording(uuid, uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_library_provider_recording(p_provider_id uuid, p_provider_recording_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    local_recording_id uuid;
BEGIN
    IF p_provider_id IS NULL OR p_provider_recording_id IS NULL THEN
        RETURN;
    END IF;
    FOR local_recording_id IN
        SELECT DISTINCT binding.local_recording_id
        FROM public.provider_local_recording binding
        WHERE binding.provider_id = p_provider_id
          AND binding.provider_recording_id = p_provider_recording_id
    LOOP
        PERFORM public.notify_library_recording(local_recording_id);
    END LOOP;
END;
$$;


--
-- Name: notify_library_provider_release(uuid, uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_library_provider_release(p_provider_id uuid, p_provider_release_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    local_release_id uuid;
BEGIN
    IF p_provider_id IS NULL OR p_provider_release_id IS NULL THEN
        RETURN;
    END IF;
    FOR local_release_id IN
        SELECT DISTINCT binding.local_release_id
        FROM public.provider_local_release binding
        WHERE binding.provider_id = p_provider_id
          AND binding.provider_release_id = p_provider_release_id
    LOOP
        PERFORM public.notify_library_release(local_release_id);
    END LOOP;
END;
$$;


--
-- Name: notify_library_provider_release_credits(jsonb); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_library_provider_release_credits(p_fields jsonb) RETURNS void
    LANGUAGE plpgsql
    AS $_$
DECLARE
    artist_key text;
BEGIN
    IF p_fields IS NULL THEN
        RETURN;
    END IF;
    IF jsonb_typeof(p_fields -> 'artist-credit') IS DISTINCT FROM 'array' THEN
        RETURN;
    END IF;
    FOR artist_key IN
        SELECT DISTINCT lower(credit #>> '{artist,id}')
        FROM jsonb_array_elements(p_fields -> 'artist-credit') credit
        WHERE credit #>> '{artist,id}' ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'
    LOOP
        PERFORM public.notify_library_artist_mbid(artist_key::uuid);
    END LOOP;
END;
$_$;


--
-- Name: notify_library_provider_source_entity(uuid, text, text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_library_provider_source_entity(p_provider_id uuid, p_entity_kind text, p_provider_key text) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    local_id uuid;
BEGIN
    IF p_provider_id IS NULL OR p_provider_key IS NULL THEN
        RETURN;
    END IF;
    IF p_entity_kind = 'artist' THEN
        FOR local_id IN
            SELECT DISTINCT binding.local_artist_id
            FROM public.provider_artist provider_artist_row
            JOIN public.provider_local_artist binding
              ON binding.provider_id = provider_artist_row.provider_id
             AND binding.provider_artist_id = provider_artist_row.id
            WHERE provider_artist_row.provider_id = p_provider_id
              AND provider_artist_row.provider_key = p_provider_key
        LOOP
            PERFORM public.notify_data_change('library-artist', local_id);
        END LOOP;
    ELSIF p_entity_kind = 'release' THEN
        FOR local_id IN
            SELECT DISTINCT binding.local_release_id
            FROM public.provider_release provider_release_row
            JOIN public.provider_local_release binding
              ON binding.provider_id = provider_release_row.provider_id
             AND binding.provider_release_id = provider_release_row.id
            WHERE provider_release_row.provider_id = p_provider_id
              AND provider_release_row.provider_key = p_provider_key
        LOOP
            PERFORM public.notify_library_release(local_id);
        END LOOP;
    ELSIF p_entity_kind = 'recording' THEN
        FOR local_id IN
            SELECT DISTINCT binding.local_recording_id
            FROM public.provider_recording provider_recording_row
            JOIN public.provider_local_recording binding
              ON binding.provider_id = provider_recording_row.provider_id
             AND binding.provider_recording_id = provider_recording_row.id
            WHERE provider_recording_row.provider_id = p_provider_id
              AND provider_recording_row.provider_key = p_provider_key
        LOOP
            PERFORM public.notify_library_recording(local_id);
        END LOOP;
    END IF;
END;
$$;


--
-- Name: notify_library_recording(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_library_recording(p_recording_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    release_id uuid;
BEGIN
    IF p_recording_id IS NULL THEN
        RETURN;
    END IF;
    FOR release_id IN
        SELECT DISTINCT position.release_id
        FROM public.release_track position
        WHERE position.recording_id = p_recording_id
    LOOP
        PERFORM public.notify_library_release(release_id);
    END LOOP;
END;
$$;


--
-- Name: notify_library_release(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_library_release(p_release_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    artist_id uuid;
BEGIN
    IF p_release_id IS NULL THEN
        RETURN;
    END IF;
    PERFORM public.notify_data_change('library-release', p_release_id);
    FOR artist_id IN
        SELECT DISTINCT credit.artist_id
        FROM public.release_artist credit
        WHERE credit.release_id = p_release_id
    LOOP
        PERFORM public.notify_data_change('library-artist', artist_id);
    END LOOP;
END;
$$;


--
-- Name: notify_library_source_root(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_library_source_root(p_root_id uuid) RETURNS boolean
    LANGUAGE plpgsql
    AS $$
DECLARE
    variant_id uuid;
    linked boolean := false;
BEGIN
    IF p_root_id IS NULL THEN
        RETURN false;
    END IF;
    FOR variant_id IN
        SELECT DISTINCT location.media_variant_id
        FROM public.source_location location
        WHERE location.source_root_id = p_root_id
          AND location.media_variant_id IS NOT NULL
    LOOP
        IF public.notify_library_media_variant(variant_id) THEN
            linked := true;
        END IF;
    END LOOP;
    RETURN linked;
END;
$$;


--
-- Name: notify_library_track(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_library_track(p_track_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    release_id uuid;
BEGIN
    IF p_track_id IS NULL THEN
        RETURN;
    END IF;
    FOR release_id IN
        SELECT DISTINCT position.release_id
        FROM public.release_track position
        WHERE position.track_id = p_track_id
    LOOP
        PERFORM public.notify_library_release(release_id);
    END LOOP;
END;
$$;


--
-- Name: notify_local_artist_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_local_artist_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    artist_id uuid;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.name IS NOT DISTINCT FROM NEW.name
           AND OLD.metadata IS NOT DISTINCT FROM NEW.metadata
           AND OLD.metadata_revision IS NOT DISTINCT FROM NEW.metadata_revision
           AND OLD.catalog_visible IS NOT DISTINCT FROM NEW.catalog_visible THEN
            RETURN NEW;
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        artist_id := OLD.id;
    ELSE
        artist_id := NEW.id;
    END IF;
    PERFORM public.notify_data_change('library-list');
    PERFORM public.notify_data_change('library-artist', artist_id);
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: notify_local_recording_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_local_recording_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.title IS NOT DISTINCT FROM NEW.title
           AND OLD.metadata IS NOT DISTINCT FROM NEW.metadata
           AND OLD.metadata_revision IS NOT DISTINCT FROM NEW.metadata_revision THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_recording(OLD.id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_library_recording(NEW.id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_local_release_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_local_release_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.title IS NOT DISTINCT FROM NEW.title
           AND OLD.metadata IS NOT DISTINCT FROM NEW.metadata
           AND OLD.metadata_revision IS NOT DISTINCT FROM NEW.metadata_revision
           AND OLD.primary_artist_id IS NOT DISTINCT FROM NEW.primary_artist_id THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_release(OLD.id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_library_release(NEW.id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_local_track_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_local_track_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.title IS NOT DISTINCT FROM NEW.title
           AND OLD.metadata IS NOT DISTINCT FROM NEW.metadata
           AND OLD.metadata_revision IS NOT DISTINCT FROM NEW.metadata_revision THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_track(OLD.id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_library_track(NEW.id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_media_metadata_result_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_media_metadata_result_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'INSERT' THEN
        RETURN NEW;
    END IF;
    IF OLD.tag_encoding IS NOT DISTINCT FROM NEW.tag_encoding
       AND OLD.observed_tags IS NOT DISTINCT FROM NEW.observed_tags THEN
        RETURN NEW;
    END IF;
    PERFORM public.notify_incoming_metadata_result(NEW.id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_operation_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_operation_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM pg_notify('operation_changed', OLD.id::text);
        RETURN OLD;
    END IF;
    PERFORM pg_notify('operation_changed', NEW.id::text);
    RETURN NEW;
END;
$$;


--
-- Name: notify_pending_publication_update_after_attempt_delete(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_pending_publication_update_after_attempt_delete() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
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
$$;


--
-- Name: notify_provider_artist_discography_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_provider_artist_discography_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.provider_source_id IS NOT DISTINCT FROM NEW.provider_source_id
           AND OLD.provider_id IS NOT DISTINCT FROM NEW.provider_id
           AND OLD.configuration_identity IS NOT DISTINCT FROM NEW.configuration_identity
           AND OLD.artist_mbid IS NOT DISTINCT FROM NEW.artist_mbid
           AND OLD.release_count IS NOT DISTINCT FROM NEW.release_count
           AND OLD.release_mbids IS NOT DISTINCT FROM NEW.release_mbids
           AND OLD.content_revision IS NOT DISTINCT FROM NEW.content_revision THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_artist_mbid(OLD.artist_mbid);
        RETURN OLD;
    END IF;
    PERFORM public.notify_library_artist_mbid(NEW.artist_mbid);
    RETURN NEW;
END;
$$;


--
-- Name: notify_provider_local_artist_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_provider_local_artist_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.provider_id IS NOT DISTINCT FROM NEW.provider_id
           AND OLD.provider_artist_id IS NOT DISTINCT FROM NEW.provider_artist_id
           AND OLD.local_artist_id IS NOT DISTINCT FROM NEW.local_artist_id
           AND OLD.method IS NOT DISTINCT FROM NEW.method
           AND OLD.policy_version IS NOT DISTINCT FROM NEW.policy_version THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_data_change('library-artist', OLD.local_artist_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_data_change('library-artist', NEW.local_artist_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_provider_local_recording_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_provider_local_recording_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.provider_id IS NOT DISTINCT FROM NEW.provider_id
           AND OLD.provider_recording_id IS NOT DISTINCT FROM NEW.provider_recording_id
           AND OLD.local_recording_id IS NOT DISTINCT FROM NEW.local_recording_id
           AND OLD.method IS NOT DISTINCT FROM NEW.method
           AND OLD.policy_version IS NOT DISTINCT FROM NEW.policy_version THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_recording(OLD.local_recording_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_library_recording(NEW.local_recording_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_provider_local_release_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_provider_local_release_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.provider_id IS NOT DISTINCT FROM NEW.provider_id
           AND OLD.provider_release_id IS NOT DISTINCT FROM NEW.provider_release_id
           AND OLD.local_release_id IS NOT DISTINCT FROM NEW.local_release_id
           AND OLD.method IS NOT DISTINCT FROM NEW.method
           AND OLD.policy_version IS NOT DISTINCT FROM NEW.policy_version THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_release(OLD.local_release_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_library_release(NEW.local_release_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_provider_source_entity_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_provider_source_entity_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.provider_source_id IS NOT DISTINCT FROM NEW.provider_source_id
           AND OLD.provider_id IS NOT DISTINCT FROM NEW.provider_id
           AND OLD.entity_kind IS NOT DISTINCT FROM NEW.entity_kind
           AND OLD.provider_key IS NOT DISTINCT FROM NEW.provider_key
           AND OLD.name IS NOT DISTINCT FROM NEW.name
           AND OLD.fields IS NOT DISTINCT FROM NEW.fields
           AND OLD.field_evidence IS NOT DISTINCT FROM NEW.field_evidence
           AND OLD.authority IS NOT DISTINCT FROM NEW.authority
           AND OLD.complete IS NOT DISTINCT FROM NEW.complete THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_provider_source_entity(OLD.provider_id, OLD.entity_kind, OLD.provider_key);
        IF OLD.entity_kind = 'release' THEN
            PERFORM public.notify_library_provider_release_credits(OLD.fields);
        END IF;
        RETURN OLD;
    ELSIF TG_OP = 'INSERT' THEN
        PERFORM public.notify_library_provider_source_entity(NEW.provider_id, NEW.entity_kind, NEW.provider_key);
        IF NEW.entity_kind = 'release' THEN
            PERFORM public.notify_library_provider_release_credits(NEW.fields);
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.provider_id IS DISTINCT FROM NEW.provider_id
       OR OLD.entity_kind IS DISTINCT FROM NEW.entity_kind
       OR OLD.provider_key IS DISTINCT FROM NEW.provider_key THEN
        PERFORM public.notify_library_provider_source_entity(OLD.provider_id, OLD.entity_kind, OLD.provider_key);
    END IF;
    PERFORM public.notify_library_provider_source_entity(NEW.provider_id, NEW.entity_kind, NEW.provider_key);
    IF OLD.entity_kind = 'release' AND (OLD.fields IS DISTINCT FROM NEW.fields OR OLD.entity_kind IS DISTINCT FROM NEW.entity_kind) THEN
        PERFORM public.notify_library_provider_release_credits(OLD.fields);
    END IF;
    IF NEW.entity_kind = 'release' THEN
        PERFORM public.notify_library_provider_release_credits(NEW.fields);
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: notify_provider_source_release_artist_credit_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_provider_source_release_artist_credit_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.provider_source_id IS NOT DISTINCT FROM NEW.provider_source_id
           AND OLD.provider_id IS NOT DISTINCT FROM NEW.provider_id
           AND OLD.release_id IS NOT DISTINCT FROM NEW.release_id
           AND OLD.position IS NOT DISTINCT FROM NEW.position
           AND OLD.artist_id IS NOT DISTINCT FROM NEW.artist_id
           AND OLD.name IS NOT DISTINCT FROM NEW.name
           AND OLD.name_join_phrase IS NOT DISTINCT FROM NEW.name_join_phrase
           AND OLD.present IS NOT DISTINCT FROM NEW.present THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_provider_release(OLD.provider_id, OLD.release_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_library_provider_release(NEW.provider_id, NEW.release_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_provider_source_release_track_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_provider_source_release_track_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.provider_source_id IS NOT DISTINCT FROM NEW.provider_source_id
           AND OLD.provider_id IS NOT DISTINCT FROM NEW.provider_id
           AND OLD.track_id IS NOT DISTINCT FROM NEW.track_id
           AND OLD.release_id IS NOT DISTINCT FROM NEW.release_id
           AND OLD.recording_id IS NOT DISTINCT FROM NEW.recording_id
           AND OLD.medium IS NOT DISTINCT FROM NEW.medium
           AND OLD.position IS NOT DISTINCT FROM NEW.position
           AND OLD.displayed_number IS NOT DISTINCT FROM NEW.displayed_number
           AND OLD.present IS NOT DISTINCT FROM NEW.present THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_provider_release(OLD.provider_id, OLD.release_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_library_provider_release(NEW.provider_id, NEW.release_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_publication_cleanup_hold_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_publication_cleanup_hold_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_notify('publication_cleanup_hold_wake', OLD.source_location_id::text || ':' || OLD.work_id::text);
    RETURN OLD;
END
$$;


--
-- Name: notify_publication_cleanup_hold_registration(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_publication_cleanup_hold_registration() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_notify('publication_cleanup_hold_wake', 'origin:' || NEW.origin_id::text);
    RETURN NEW;
END
$$;


--
-- Name: notify_publication_namespace_state_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_publication_namespace_state_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.output_epoch IS NOT DISTINCT FROM NEW.output_epoch THEN
        RETURN NEW;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: notify_recording_artist_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_recording_artist_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.recording_id IS NOT DISTINCT FROM NEW.recording_id
           AND OLD.position IS NOT DISTINCT FROM NEW.position
           AND OLD.artist_id IS NOT DISTINCT FROM NEW.artist_id
           AND OLD.name IS NOT DISTINCT FROM NEW.name
           AND OLD.name_join_phrase IS NOT DISTINCT FROM NEW.name_join_phrase
           AND OLD.role IS NOT DISTINCT FROM NEW.role THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_recording(OLD.recording_id);
        PERFORM public.notify_data_change('library-artist', OLD.artist_id);
        RETURN OLD;
    ELSIF TG_OP = 'INSERT' THEN
        PERFORM public.notify_library_recording(NEW.recording_id);
        PERFORM public.notify_data_change('library-artist', NEW.artist_id);
        RETURN NEW;
    END IF;
    IF OLD.recording_id IS DISTINCT FROM NEW.recording_id THEN
        PERFORM public.notify_library_recording(OLD.recording_id);
    END IF;
    PERFORM public.notify_library_recording(NEW.recording_id);
    IF OLD.artist_id IS DISTINCT FROM NEW.artist_id THEN
        PERFORM public.notify_data_change('library-artist', OLD.artist_id);
    END IF;
    PERFORM public.notify_data_change('library-artist', NEW.artist_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_release_artist_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_release_artist_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.release_id IS NOT DISTINCT FROM NEW.release_id
           AND OLD.position IS NOT DISTINCT FROM NEW.position
           AND OLD.artist_id IS NOT DISTINCT FROM NEW.artist_id
           AND OLD.name IS NOT DISTINCT FROM NEW.name
           AND OLD.name_join_phrase IS NOT DISTINCT FROM NEW.name_join_phrase
           AND OLD.role IS NOT DISTINCT FROM NEW.role THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_release(OLD.release_id);
        PERFORM public.notify_data_change('library-artist', OLD.artist_id);
        RETURN OLD;
    ELSIF TG_OP = 'INSERT' THEN
        PERFORM public.notify_library_release(NEW.release_id);
        PERFORM public.notify_data_change('library-artist', NEW.artist_id);
        RETURN NEW;
    END IF;
    IF OLD.release_id IS DISTINCT FROM NEW.release_id THEN
        PERFORM public.notify_library_release(OLD.release_id);
    END IF;
    PERFORM public.notify_library_release(NEW.release_id);
    IF OLD.artist_id IS DISTINCT FROM NEW.artist_id THEN
        PERFORM public.notify_data_change('library-artist', OLD.artist_id);
    END IF;
    PERFORM public.notify_data_change('library-artist', NEW.artist_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_release_medium_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_release_medium_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.release_id IS NOT DISTINCT FROM NEW.release_id
           AND OLD.medium IS NOT DISTINCT FROM NEW.medium
           AND OLD.title IS NOT DISTINCT FROM NEW.title
           AND OLD.format IS NOT DISTINCT FROM NEW.format THEN
            RETURN NEW;
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_release(OLD.release_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_library_release(NEW.release_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_release_publication_cover_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_release_publication_cover_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.release_id IS NOT DISTINCT FROM NEW.release_id
           AND OLD.revision IS NOT DISTINCT FROM NEW.revision
           AND OLD.mode IS NOT DISTINCT FROM NEW.mode
           AND OLD.selected_generation IS NOT DISTINCT FROM NEW.selected_generation
           AND OLD.selected_mime IS NOT DISTINCT FROM NEW.selected_mime
           AND OLD.selected_sha256 IS NOT DISTINCT FROM NEW.selected_sha256
           AND OLD.selected_size IS NOT DISTINCT FROM NEW.selected_size
           AND OLD.pending_generation IS NOT DISTINCT FROM NEW.pending_generation
           AND OLD.pending_mime IS NOT DISTINCT FROM NEW.pending_mime
           AND OLD.pending_sha256 IS NOT DISTINCT FROM NEW.pending_sha256
           AND OLD.pending_size IS NOT DISTINCT FROM NEW.pending_size
           AND OLD.warning IS NOT DISTINCT FROM NEW.warning THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_release(OLD.release_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_library_release(NEW.release_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_release_track_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_release_track_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.release_id IS NOT DISTINCT FROM NEW.release_id
           AND OLD.position IS NOT DISTINCT FROM NEW.position
           AND OLD.track_id IS NOT DISTINCT FROM NEW.track_id
           AND OLD.recording_id IS NOT DISTINCT FROM NEW.recording_id
           AND OLD.medium IS NOT DISTINCT FROM NEW.medium
           AND OLD.displayed_number IS NOT DISTINCT FROM NEW.displayed_number
           AND OLD.id IS NOT DISTINCT FROM NEW.id
           AND OLD.metadata_revision IS NOT DISTINCT FROM NEW.metadata_revision
           AND OLD.primary_artist_id IS NOT DISTINCT FROM NEW.primary_artist_id
           AND OLD.metadata IS NOT DISTINCT FROM NEW.metadata
           AND OLD.duration_ms IS NOT DISTINCT FROM NEW.duration_ms THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_release(OLD.release_id);
        PERFORM public.notify_library_track(OLD.track_id);
        PERFORM public.notify_library_recording(OLD.recording_id);
        RETURN OLD;
    ELSIF TG_OP = 'INSERT' THEN
        PERFORM public.notify_library_release(NEW.release_id);
        PERFORM public.notify_library_track(NEW.track_id);
        PERFORM public.notify_library_recording(NEW.recording_id);
        RETURN NEW;
    END IF;
    IF OLD.release_id IS DISTINCT FROM NEW.release_id THEN
        PERFORM public.notify_library_release(OLD.release_id);
    END IF;
    PERFORM public.notify_library_release(NEW.release_id);
    IF OLD.track_id IS DISTINCT FROM NEW.track_id THEN
        PERFORM public.notify_library_track(OLD.track_id);
    END IF;
    PERFORM public.notify_library_track(NEW.track_id);
    IF OLD.recording_id IS DISTINCT FROM NEW.recording_id THEN
        PERFORM public.notify_library_recording(OLD.recording_id);
    END IF;
    PERFORM public.notify_library_recording(NEW.recording_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_source_location_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_source_location_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    linked boolean := false;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.media_variant_id IS NOT DISTINCT FROM NEW.media_variant_id
           AND OLD.source_root_id IS NOT DISTINCT FROM NEW.source_root_id
           AND OLD.relative_path IS NOT DISTINCT FROM NEW.relative_path
           AND OLD.size_bytes IS NOT DISTINCT FROM NEW.size_bytes
           AND OLD.mtime IS NOT DISTINCT FROM NEW.mtime
           AND OLD.probe_status IS NOT DISTINCT FROM NEW.probe_status
           AND OLD.safe_error IS NOT DISTINCT FROM NEW.safe_error THEN
            RETURN NEW;
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF public.notify_library_media_variant(OLD.media_variant_id) THEN
            PERFORM public.notify_data_change('library-list');
        END IF;
        RETURN OLD;
    ELSIF TG_OP = 'INSERT' THEN
        IF public.notify_library_media_variant(NEW.media_variant_id) THEN
            PERFORM public.notify_data_change('library-list');
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.media_variant_id IS DISTINCT FROM NEW.media_variant_id THEN
        IF public.notify_library_media_variant(OLD.media_variant_id) THEN
            linked := true;
        END IF;
    END IF;
    IF public.notify_library_media_variant(NEW.media_variant_id) THEN
        linked := true;
    END IF;
    IF linked THEN
        PERFORM public.notify_data_change('library-list');
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: notify_source_root_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_source_root_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.configured_path IS NOT DISTINCT FROM NEW.configured_path
           AND OLD.display_name IS NOT DISTINCT FROM NEW.display_name
           AND OLD.inventory_path IS NOT DISTINCT FROM NEW.inventory_path
           AND OLD.status IS NOT DISTINCT FROM NEW.status
           AND OLD.safe_error IS NOT DISTINCT FROM NEW.safe_error
           AND OLD.processing_mode IS NOT DISTINCT FROM NEW.processing_mode THEN
            RETURN NEW;
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF public.notify_library_source_root(OLD.id) THEN
            PERFORM public.notify_data_change('library-list');
        END IF;
        RETURN OLD;
    END IF;
    IF public.notify_library_source_root(NEW.id) THEN
        PERFORM public.notify_data_change('library-list');
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: notify_source_work_variant_identity_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_source_work_variant_identity_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.work_id IS NOT DISTINCT FROM NEW.work_id
           AND OLD.media_variant_id IS NOT DISTINCT FROM NEW.media_variant_id THEN
            RETURN NEW;
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF EXISTS (SELECT 1 FROM public.track_source track_source_row WHERE track_source_row.media_variant_id = OLD.media_variant_id) THEN
            PERFORM public.notify_incoming_work(OLD.work_id);
        END IF;
        RETURN OLD;
    ELSIF TG_OP = 'INSERT' THEN
        IF EXISTS (SELECT 1 FROM public.track_source track_source_row WHERE track_source_row.media_variant_id = NEW.media_variant_id) THEN
            PERFORM public.notify_incoming_work(NEW.work_id);
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.work_id IS DISTINCT FROM NEW.work_id
       OR OLD.media_variant_id IS DISTINCT FROM NEW.media_variant_id THEN
        IF EXISTS (SELECT 1 FROM public.track_source track_source_row WHERE track_source_row.media_variant_id = OLD.media_variant_id) THEN
            PERFORM public.notify_incoming_work(OLD.work_id);
        END IF;
    END IF;
    IF EXISTS (SELECT 1 FROM public.track_source track_source_row WHERE track_source_row.media_variant_id = NEW.media_variant_id) THEN
        PERFORM public.notify_incoming_work(NEW.work_id);
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: notify_track_artist_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_track_artist_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.track_id IS NOT DISTINCT FROM NEW.track_id
           AND OLD.position IS NOT DISTINCT FROM NEW.position
           AND OLD.artist_id IS NOT DISTINCT FROM NEW.artist_id
           AND OLD.name IS NOT DISTINCT FROM NEW.name
           AND OLD.name_join_phrase IS NOT DISTINCT FROM NEW.name_join_phrase
           AND OLD.role IS NOT DISTINCT FROM NEW.role THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_track(OLD.track_id);
        PERFORM public.notify_data_change('library-artist', OLD.artist_id);
        RETURN OLD;
    ELSIF TG_OP = 'INSERT' THEN
        PERFORM public.notify_library_track(NEW.track_id);
        PERFORM public.notify_data_change('library-artist', NEW.artist_id);
        RETURN NEW;
    END IF;
    IF OLD.track_id IS DISTINCT FROM NEW.track_id THEN
        PERFORM public.notify_library_track(OLD.track_id);
    END IF;
    PERFORM public.notify_library_track(NEW.track_id);
    IF OLD.artist_id IS DISTINCT FROM NEW.artist_id THEN
        PERFORM public.notify_data_change('library-artist', OLD.artist_id);
    END IF;
    PERFORM public.notify_data_change('library-artist', NEW.artist_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_track_publication_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_track_publication_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    release_id uuid;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.position_id IS NOT DISTINCT FROM NEW.position_id
           AND OLD.epoch IS NOT DISTINCT FROM NEW.epoch
           AND OLD.generation IS NOT DISTINCT FROM NEW.generation
           AND OLD.relative_path IS NOT DISTINCT FROM NEW.relative_path
           AND OLD.ownership IS NOT DISTINCT FROM NEW.ownership
           AND OLD.actual_audio IS NOT DISTINCT FROM NEW.actual_audio
           AND OLD.actual_metadata IS NOT DISTINCT FROM NEW.actual_metadata
           AND OLD.actual_assets IS NOT DISTINCT FROM NEW.actual_assets
           AND OLD.quality_policy_version IS NOT DISTINCT FROM NEW.quality_policy_version
           AND OLD.validated_at IS NOT DISTINCT FROM NEW.validated_at
           AND OLD.initial_lyrics IS NOT DISTINCT FROM NEW.initial_lyrics
           AND OLD.cover_embedding IS NOT DISTINCT FROM NEW.cover_embedding
           AND OLD.matching_confidence IS NOT DISTINCT FROM NEW.matching_confidence THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        SELECT position.release_id INTO release_id FROM public.release_track position WHERE position.id = OLD.position_id;
        PERFORM public.notify_library_release(release_id);
        RETURN OLD;
    END IF;
    SELECT position.release_id INTO release_id FROM public.release_track position WHERE position.id = NEW.position_id;
    PERFORM public.notify_library_release(release_id);
    RETURN NEW;
END;
$$;


--
-- Name: notify_track_source_data_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.notify_track_source_data_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.id IS NOT DISTINCT FROM NEW.id
           AND OLD.track_id IS NOT DISTINCT FROM NEW.track_id
           AND OLD.media_variant_id IS NOT DISTINCT FROM NEW.media_variant_id
           AND OLD.selected IS NOT DISTINCT FROM NEW.selected
           AND OLD.compatible IS NOT DISTINCT FROM NEW.compatible
           AND OLD.decision_method IS NOT DISTINCT FROM NEW.decision_method
           AND OLD.policy_version IS NOT DISTINCT FROM NEW.policy_version
           AND OLD.metadata IS NOT DISTINCT FROM NEW.metadata
           AND OLD.source_metadata_result_id IS NOT DISTINCT FROM NEW.source_metadata_result_id THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_track(OLD.track_id);
        IF NOT EXISTS (SELECT 1 FROM public.track_source track_source_row WHERE track_source_row.media_variant_id = OLD.media_variant_id) THEN
            PERFORM public.notify_incoming_media_variant(OLD.media_variant_id);
        END IF;
        RETURN OLD;
    ELSIF TG_OP = 'INSERT' THEN
        PERFORM public.notify_library_track(NEW.track_id);
        IF (SELECT count(*) FROM public.track_source track_source_row WHERE track_source_row.media_variant_id = NEW.media_variant_id) = 1 THEN
            PERFORM public.notify_incoming_media_variant(NEW.media_variant_id);
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.track_id IS DISTINCT FROM NEW.track_id THEN
        PERFORM public.notify_library_track(OLD.track_id);
    END IF;
    PERFORM public.notify_library_track(NEW.track_id);
    IF OLD.media_variant_id IS DISTINCT FROM NEW.media_variant_id THEN
        IF NOT EXISTS (SELECT 1 FROM public.track_source track_source_row WHERE track_source_row.media_variant_id = OLD.media_variant_id) THEN
            PERFORM public.notify_incoming_media_variant(OLD.media_variant_id);
        END IF;
        IF (SELECT count(*) FROM public.track_source track_source_row WHERE track_source_row.media_variant_id = NEW.media_variant_id) = 1 THEN
            PERFORM public.notify_incoming_media_variant(NEW.media_variant_id);
        END IF;
    ELSIF OLD.decision_method IS DISTINCT FROM NEW.decision_method THEN
        -- Manual/automatic promotion changes only the matching review detail.
        PERFORM public.notify_incoming_media_variant_detail(NEW.media_variant_id);
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: prevent_release_artist_truncate_orphans(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.prevent_release_artist_truncate_orphans() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION USING
        ERRCODE = '23514',
        MESSAGE = 'cannot truncate release_artist; delete the library graph transactionally';
END
$$;


--
-- Name: prevent_release_track_truncate_orphans(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.prevent_release_track_truncate_orphans() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION USING
        ERRCODE = '23514',
        MESSAGE = 'cannot truncate release_track; delete the library graph transactionally';
END
$$;


--
-- Name: prevent_source_analysis_work_execution_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.prevent_source_analysis_work_execution_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'source analysis work execution identity is immutable';
END;
$$;


--
-- Name: prevent_source_work_variant_identity_rekey(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.prevent_source_work_variant_identity_rekey() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
	IF NEW.work_id IS DISTINCT FROM OLD.work_id OR NEW.media_variant_id IS DISTINCT FROM OLD.media_variant_id THEN
		RAISE EXCEPTION 'source work variant identity is immutable';
	END IF;
	RETURN NEW;
END;
$$;


--
-- Name: protect_matching_run_quiescence_timestamp(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_matching_run_quiescence_timestamp() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.quiesced_at IS NOT NULL THEN
            RAISE EXCEPTION 'matching run cannot be inserted already quiesced';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.quiesced_at IS NOT NULL AND NEW.quiesced_at IS DISTINCT FROM OLD.quiesced_at THEN
        RAISE EXCEPTION 'matching run quiescence timestamp is write-once';
    END IF;
    IF OLD.quiesced_at IS NULL AND NEW.quiesced_at IS NOT NULL AND
       (NEW.active_river_job_id IS NOT NULL OR NEW.active_river_attempt IS NOT NULL OR NEW.active_execution_epoch IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot quiesce a matching run with an active owner';
    END IF;
    IF OLD.quiesced_at IS NULL AND NEW.quiesced_at IS NOT NULL AND NEW.quiesced_at <> transaction_timestamp() THEN
        RAISE EXCEPTION 'matching run quiescence timestamp must be database-authored';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: protect_ordinary_publication_install_attempt(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_ordinary_publication_install_attempt() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF (to_jsonb(OLD) - 'phase') IS DISTINCT FROM (to_jsonb(NEW) - 'phase')
       AND EXISTS (SELECT 1 FROM public.publication_ordinary_install_permit WHERE operation_id=OLD.operation_id) THEN
        RAISE EXCEPTION 'ordinary publication installation is unresolved'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_ordinary_install_pending';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: protect_ordinary_publication_install_current(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_ordinary_publication_install_current() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND (OLD.position_id, OLD.epoch, OLD.generation, OLD.relative_path, OLD.ownership)
        IS NOT DISTINCT FROM (NEW.position_id, NEW.epoch, NEW.generation, NEW.relative_path, NEW.ownership) THEN
        RETURN NEW;
    END IF;
    IF EXISTS (SELECT 1 FROM public.publication_ordinary_install_permit p
        WHERE p.epoch=OLD.epoch AND (p.position_id=OLD.position_id OR p.predecessor_position_id=OLD.position_id
            OR p.relative_path=OLD.relative_path OR p.predecessor_relative_path=OLD.relative_path)) THEN
        RAISE EXCEPTION 'ordinary publication installation is unresolved'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_ordinary_install_pending';
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;


--
-- Name: protect_ordinary_publication_install_member(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_ordinary_publication_install_member() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.publication_ordinary_install_permit WHERE operation_id=OLD.operation_id) THEN
        RAISE EXCEPTION 'ordinary publication installation is unresolved'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_ordinary_install_pending';
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;


--
-- Name: protect_ordinary_publication_install_receipt(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_ordinary_publication_install_receipt() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF (to_jsonb(OLD) - 'recovery_river_job_id' - 'automatic_recovery_rearmed')
       IS DISTINCT FROM (to_jsonb(NEW) - 'recovery_river_job_id' - 'automatic_recovery_rearmed')
       OR (OLD.automatic_recovery_rearmed AND NOT NEW.automatic_recovery_rearmed) THEN
        RAISE EXCEPTION 'ordinary publication installation receipt is immutable'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_ordinary_install_pending';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: protect_prepared_publication_install_attempt(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_prepared_publication_install_attempt() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF (to_jsonb(OLD) - 'phase') IS DISTINCT FROM (to_jsonb(NEW) - 'phase')
       AND EXISTS (SELECT 1 FROM public.publication_prepared_install_permit WHERE operation_id=OLD.operation_id) THEN
        RAISE EXCEPTION 'prepared publication installation is unresolved' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: protect_prepared_publication_install_current(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_prepared_publication_install_current() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND (OLD.position_id, OLD.epoch, OLD.generation, OLD.relative_path, OLD.ownership)
        IS NOT DISTINCT FROM (NEW.position_id, NEW.epoch, NEW.generation, NEW.relative_path, NEW.ownership) THEN
        RETURN NEW;
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.publication_install_endpoint
        WHERE epoch=OLD.epoch AND permit_kind='prepared' AND (
            (endpoint_kind='position' AND endpoint_value=OLD.position_id::text)
            OR (endpoint_kind='path' AND endpoint_value=OLD.relative_path))
    ) THEN
        RAISE EXCEPTION 'prepared publication installation is unresolved'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_prepared_install_pending';
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;


--
-- Name: protect_prepared_publication_install_receipt(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_prepared_publication_install_receipt() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF (to_jsonb(OLD) - 'automatic_recovery_rearmed') IS DISTINCT FROM (to_jsonb(NEW) - 'automatic_recovery_rearmed')
       OR (OLD.automatic_recovery_rearmed AND NOT NEW.automatic_recovery_rearmed) THEN
        RAISE EXCEPTION 'prepared publication installation receipt is immutable'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'publication_prepared_install_pending';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: protect_source_cleanup_explicit_retry_binding(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_source_cleanup_explicit_retry_binding() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.consumed_claim_uuid IS NOT NULL AND
       ROW(NEW.consumed_application_attempt, NEW.consumed_river_job_id, NEW.consumed_claim_uuid)
       IS DISTINCT FROM ROW(OLD.consumed_application_attempt, OLD.consumed_river_job_id, OLD.consumed_claim_uuid) THEN
        RAISE EXCEPTION 'source cleanup retry consumption is immutable' USING ERRCODE='23514';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR NEW.recovery_operation_id IS DISTINCT FROM OLD.recovery_operation_id
       OR NEW.original_operation_id IS DISTINCT FROM OLD.original_operation_id
       OR NEW.original_application_attempt IS DISTINCT FROM OLD.original_application_attempt
       OR NEW.original_river_job_id IS DISTINCT FROM OLD.original_river_job_id
       OR NEW.original_claim_uuid IS DISTINCT FROM OLD.original_claim_uuid
       OR NEW.position_id IS DISTINCT FROM OLD.position_id OR NEW.epoch IS DISTINCT FROM OLD.epoch
       OR NEW.publication_generation IS DISTINCT FROM OLD.publication_generation
       OR NEW.binding IS DISTINCT FROM OLD.binding OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'source cleanup retry binding is immutable' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $$;


--
-- Name: protect_source_cleanup_explicit_retry_item(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_source_cleanup_explicit_retry_item() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE op_state text;
BEGIN
    IF TG_OP='UPDATE' THEN
        RAISE EXCEPTION 'source cleanup retry item binding is immutable' USING ERRCODE='23514';
    END IF;
    SELECT op.state INTO op_state FROM public.source_cleanup_explicit_retry retry
    JOIN public.operation op ON op.id=retry.recovery_operation_id WHERE retry.id=OLD.retry_id;
    IF op_state IN ('queued','running') THEN
        RAISE EXCEPTION 'active source cleanup retry item binding is immutable' USING ERRCODE='23514';
    END IF;
    RETURN OLD;
END $$;


--
-- Name: protect_source_cleanup_recovery_item(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_source_cleanup_recovery_item() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE proof_row jsonb;
        op_state text;
        expected jsonb;
        old_expected jsonb;
BEGIN
  IF TG_OP='UPDATE' AND ROW(NEW.original_operation_id,NEW.item_id) IS DISTINCT FROM ROW(OLD.original_operation_id,OLD.item_id) THEN
    RAISE EXCEPTION 'source cleanup recovery item identity is immutable' USING ERRCODE='23514';
  END IF;
  IF TG_OP='DELETE' THEN
    SELECT proof INTO proof_row FROM public.source_cleanup_recovery_state WHERE original_operation_id=OLD.original_operation_id;
    SELECT op.state INTO op_state FROM public.operation op WHERE op.id=OLD.original_operation_id;
    IF EXISTS (SELECT 1 FROM public.source_cleanup_frontier_transfer_proof p
      WHERE p.transaction_id=txid_current() AND p.original_operation_id=OLD.original_operation_id
        AND EXISTS (SELECT 1 FROM jsonb_array_elements(p.proof->'incoming_items') AS e(value) WHERE e.value=to_jsonb(OLD)))
       OR NOT EXISTS (SELECT 1 FROM public.source_cleanup_explicit_retry WHERE original_operation_id=OLD.original_operation_id) THEN
      RETURN OLD;
    END IF;
    RAISE EXCEPTION 'source cleanup recovery item cannot be deleted outside verified replacement or terminal retirement' USING ERRCODE='23514';
  END IF;
  SELECT proof INTO proof_row FROM public.source_cleanup_recovery_state WHERE original_operation_id=NEW.original_operation_id;
  SELECT e.value INTO expected FROM jsonb_array_elements(proof_row->'folded_items') AS e(value)
    WHERE e.value->>'original_operation_id'=NEW.original_operation_id::text AND e.value->>'item_id'=NEW.item_id::text;
  IF expected IS NULL OR expected IS DISTINCT FROM to_jsonb(NEW) THEN
    RAISE EXCEPTION 'source cleanup recovery item must exactly match the verified folded frontier' USING ERRCODE='23514';
  END IF;
  IF TG_OP='UPDATE' THEN
    SELECT e.value INTO old_expected FROM jsonb_array_elements(proof_row->'incoming_items') AS e(value)
      WHERE e.value->>'original_operation_id'=OLD.original_operation_id::text AND e.value->>'item_id'=OLD.item_id::text;
    IF old_expected IS NULL THEN
      RAISE EXCEPTION 'source cleanup recovery item update is not a verified replacement' USING ERRCODE='23514';
    END IF;
  END IF;
  RETURN NEW;
END $$;


--
-- Name: protect_source_cleanup_recovery_state(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_source_cleanup_recovery_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE staged jsonb;
BEGIN
  IF TG_OP='DELETE' THEN
    IF EXISTS (SELECT 1 FROM public.source_cleanup_explicit_retry WHERE original_operation_id=OLD.original_operation_id)
       OR EXISTS (SELECT 1 FROM public.source_cleanup_recovery_item WHERE original_operation_id=OLD.original_operation_id) THEN
      RAISE EXCEPTION 'pinned source cleanup frontier cannot be deleted' USING ERRCODE='23514';
    END IF;
    RETURN OLD;
  END IF;
  IF TG_OP='UPDATE' AND ROW(NEW.original_operation_id,NEW.revision,NEW.returned_recovery_operation_id,
      NEW.returned_application_attempt,NEW.returned_river_job_id,NEW.returned_river_attempt,
      NEW.returned_claim_uuid,NEW.returned_boot_uuid,NEW.returned_delivery_token,NEW.proof)
     IS NOT DISTINCT FROM ROW(OLD.original_operation_id,OLD.revision,OLD.returned_recovery_operation_id,
       OLD.returned_application_attempt,OLD.returned_river_job_id,OLD.returned_river_attempt,
       OLD.returned_claim_uuid,OLD.returned_boot_uuid,OLD.returned_delivery_token,OLD.proof) THEN
    RETURN NEW;
  END IF;
  IF TG_OP='UPDATE' AND (NEW.revision IS NOT DISTINCT FROM OLD.revision
      OR EXISTS (SELECT 1 FROM public.source_cleanup_explicit_retry
          WHERE original_operation_id=OLD.original_operation_id)) THEN
    RAISE EXCEPTION 'source cleanup frontier replacement requires a fresh revision and retired outgoing grant' USING ERRCODE='23514';
  END IF;
  SELECT proof INTO staged FROM public.source_cleanup_frontier_transfer_proof
    WHERE transaction_id=txid_current() AND original_operation_id=NEW.original_operation_id
      AND recovery_operation_id=NEW.returned_recovery_operation_id;
  IF staged IS NULL OR NEW.proof IS DISTINCT FROM staged
     OR NEW.returned_recovery_operation_id IS DISTINCT FROM (staged->>'returned_recovery_operation_id')::uuid
     OR NEW.returned_application_attempt IS DISTINCT FROM (staged->>'returned_application_attempt')::integer
     OR NEW.returned_river_job_id IS DISTINCT FROM (staged->>'returned_river_job_id')::bigint
     OR NEW.returned_river_attempt IS DISTINCT FROM (staged->>'returned_river_attempt')::integer
     OR NEW.returned_claim_uuid IS DISTINCT FROM (staged->>'returned_claim_uuid')::uuid
     OR NEW.returned_boot_uuid IS DISTINCT FROM (staged->>'returned_boot_uuid')::uuid
     OR NEW.returned_delivery_token IS DISTINCT FROM (staged->>'returned_delivery_token') THEN
    RAISE EXCEPTION 'source cleanup recovery state requires the canonical transfer proof' USING ERRCODE='23514';
  END IF;
  IF NEW.revision IS NULL OR NEW.revision='00000000-0000-0000-0000-000000000000'::uuid THEN
    RAISE EXCEPTION 'source cleanup recovery state revision is required' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END $$;


--
-- Name: protect_source_cleanup_retry_frontier(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_source_cleanup_retry_frontier() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.frontier_revision IS DISTINCT FROM OLD.frontier_revision THEN
    RAISE EXCEPTION 'source cleanup retry frontier revision is immutable' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END $$;


--
-- Name: protect_source_cleanup_retry_resolution(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.protect_source_cleanup_retry_resolution() RETURNS trigger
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


--
-- Name: provision_musicbrainz_binding_identity(uuid, text, text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.provision_musicbrainz_binding_identity(identity_provider uuid, identity_kind text, identity_key text) RETURNS void
    LANGUAGE sql
    AS $$
    INSERT INTO public.musicbrainz_binding_eligibility (provider_id, entity_kind, provider_key)
    SELECT identity_provider, identity_kind, identity_key
    WHERE NOT EXISTS (
        SELECT 1 FROM public.musicbrainz_binding_eligibility
        WHERE (provider_id, entity_kind, provider_key) = (identity_provider, identity_kind, identity_key)
    )
    ON CONFLICT (provider_id, entity_kind, provider_key) DO NOTHING;
$$;


--
-- Name: provision_musicbrainz_registry_identity(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.provision_musicbrainz_registry_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM public.provision_musicbrainz_binding_identity(NEW.provider_id, TG_ARGV[0], NEW.binding_provider_key);
    RETURN NULL;
END;
$$;


--
-- Name: provision_track_edition_revision(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.provision_track_edition_revision() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO public.track_edition_revision (track_id, revision) VALUES (NEW.id, 1);
    RETURN NULL;
END;
$$;


--
-- Name: reject_local_matching_receipt_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.reject_local_matching_receipt_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'local matching receipts are immutable';
END;
$$;


--
-- Name: reject_manual_matching_receipt_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.reject_manual_matching_receipt_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'manual matching receipts are immutable';
END;
$$;


--
-- Name: reject_manual_picker_search_result_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.reject_manual_picker_search_result_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'manual picker search results are immutable';
END;
$$;


--
-- Name: reject_matching_acquisition_phase_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.reject_matching_acquisition_phase_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' AND matching_run_retirement_is_authorized(OLD.run_id) THEN RETURN OLD; END IF;
    RAISE EXCEPTION 'matching acquisition phase records are append-only';
END;
$$;


--
-- Name: reject_matching_apply_receipt_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.reject_matching_apply_receipt_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' AND matching_run_retirement_is_authorized(
        (SELECT parent_run_id FROM matching_apply_request WHERE apply_operation_id = OLD.apply_operation_id)) THEN RETURN OLD; END IF;
    RAISE EXCEPTION 'matching apply receipts are immutable';
END;
$$;


--
-- Name: reject_matching_fallback_request_registration_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.reject_matching_fallback_request_registration_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' AND matching_run_retirement_is_authorized(OLD.run_id) THEN RETURN OLD; END IF;
    RAISE EXCEPTION 'matching fallback request registrations are immutable';
END;
$$;


--
-- Name: reject_matching_fallback_search_receipt_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.reject_matching_fallback_search_receipt_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' AND matching_run_retirement_is_authorized(OLD.run_id) THEN RETURN OLD; END IF;
    RAISE EXCEPTION 'matching fallback search receipts are immutable';
END;
$$;


--
-- Name: reject_matching_run_retirement_authorization_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.reject_matching_run_retirement_authorization_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' AND OLD.transaction_id = pg_current_xact_id() THEN RETURN OLD; END IF;
    RAISE EXCEPTION 'matching run retirement authorizations are write-once';
END;
$$;


--
-- Name: reject_musicbrainz_alias_issue_target_change(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.reject_musicbrainz_alias_issue_target_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE check_violation USING MESSAGE = 'a MusicBrainz alias issue target is immutable';
END;
$$;


--
-- Name: reject_publication_attempt_cover_input_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.reject_publication_attempt_cover_input_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'publication attempt cover inputs are immutable';
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.track_publication_attempt
        WHERE operation_id = OLD.operation_id AND position_id = OLD.position_id
    ) THEN
        RAISE EXCEPTION 'cannot delete publication attempt cover input while its attempt exists';
    END IF;
    RETURN OLD;
END
$$;


--
-- Name: reject_publication_cover_derivative_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.reject_publication_cover_derivative_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'publication cover derivatives are immutable';
END;
$$;


--
-- Name: reject_publication_root_abandonment_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.reject_publication_root_abandonment_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'publication root abandonment evidence is immutable';
END;
$$;


--
-- Name: reject_source_cleanup_root_abandonment_mutation(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.reject_source_cleanup_root_abandonment_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'source cleanup root abandonment evidence is immutable';
END $$;


--
-- Name: source_analysis_immutable_result(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.source_analysis_immutable_result() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'source analysis result rows are immutable';
END $$;


--
-- Name: source_analysis_work_attachment_guard(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.source_analysis_work_attachment_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.current_location_id IS NULL THEN
            NEW.current_location_id := NEW.location_id;
        END IF;
    ELSIF OLD.current_location_id IS NULL AND NEW.current_location_id IS NOT NULL THEN
        RAISE EXCEPTION 'retired source analysis work cannot be reattached';
    ELSIF OLD.invalidated_at IS NOT NULL AND NEW.invalidated_at IS DISTINCT FROM OLD.invalidated_at THEN
        RAISE EXCEPTION 'invalidated source analysis work marker is irreversible';
    ELSIF OLD.current_location_id IS NOT NULL AND NEW.current_location_id IS NULL AND NEW.invalidated_at IS NULL AND EXISTS (
        SELECT 1 FROM operation_source_work_hold hold
        JOIN operation operation ON operation.id=hold.operation_id
        WHERE hold.work_id=OLD.id AND operation.state IN ('queued','running')
    ) THEN
        RAISE EXCEPTION 'active source analysis work cannot be retired';
    END IF;
    IF NEW.invalidated_at IS NOT NULL AND NEW.current_location_id IS NOT NULL THEN
        RAISE EXCEPTION 'invalidated source analysis work cannot remain attached';
    END IF;
    RETURN NEW;
END $$;


--
-- Name: source_analysis_work_execution_requires_live_identity(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.source_analysis_work_execution_requires_live_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM 1 FROM source_analysis_work
        WHERE id=NEW.work_id AND current_location_id IS NOT NULL
          AND current_location_id=location_id AND invalidated_at IS NULL
        FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'invalidated source analysis work cannot start execution';
    END IF;
    RETURN NEW;
END $$;


--
-- Name: source_analysis_work_hold_requires_current_attachment(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.source_analysis_work_hold_requires_current_attachment() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM 1 FROM source_analysis_work
        WHERE id=NEW.work_id AND current_location_id IS NOT NULL
          AND current_location_id=location_id AND invalidated_at IS NULL
        FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'retired source analysis work cannot be held';
    END IF;
    RETURN NEW;
END $$;


--
-- Name: source_cleanup_frontier_transfer_proof(uuid, uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.source_cleanup_frontier_transfer_proof(p_original_operation_id uuid, p_recovery_operation_id uuid) RETURNS jsonb
    LANGUAGE plpgsql
    AS $$
DECLARE canonical jsonb;
BEGIN
  canonical := public.compute_source_cleanup_frontier_transfer_proof(p_original_operation_id,p_recovery_operation_id);
  INSERT INTO public.source_cleanup_frontier_transfer_proof(transaction_id,original_operation_id,recovery_operation_id,proof)
  VALUES (txid_current(),p_original_operation_id,p_recovery_operation_id,canonical);
  RETURN canonical;
END $$;


--
-- Name: source_fingerprint_result_identity_immutable(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.source_fingerprint_result_identity_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR (OLD.source_sha256 IS NOT NULL AND NEW.source_sha256 IS DISTINCT FROM OLD.source_sha256) THEN
        RAISE EXCEPTION 'source fingerprint result identity is immutable';
    END IF;
    RETURN NEW;
END $$;


--
-- Name: source_work_variant_identity_requires_live_identity(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.source_work_variant_identity_requires_live_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM 1 FROM source_analysis_work
        WHERE id=NEW.work_id AND current_location_id IS NOT NULL
          AND current_location_id=location_id AND invalidated_at IS NULL
        FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'invalidated source analysis work cannot acquire media identity';
    END IF;
    RETURN NEW;
END $$;


--
-- Name: sync_publication_install_endpoints(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.sync_publication_install_endpoints() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        DELETE FROM public.publication_install_endpoint
            WHERE operation_id=OLD.operation_id AND permit_kind=TG_ARGV[0];
        RETURN OLD;
    END IF;

    INSERT INTO public.publication_install_endpoint(epoch, operation_id, permit_kind, endpoint_kind, endpoint_value, endpoint_digest)
    SELECT NEW.epoch, NEW.operation_id, TG_ARGV[0], e.kind, e.value, sha256(convert_to(e.value, 'UTF8'))
    FROM (
        VALUES ('position', NEW.position_id::text),
               ('position', NEW.install_scope #>> '{Predecessor,PositionID}'),
               ('canonical', NEW.install_scope #>> '{Target,CanonicalKey}'),
               ('canonical', NEW.install_scope #>> '{Predecessor,CanonicalKey}'),
               ('path', NEW.install_scope #>> '{Target,RelativePath}'),
               ('path', NEW.install_scope #>> '{Predecessor,RelativePath}')
    ) AS e(kind, value)
    WHERE e.value IS NOT NULL
    GROUP BY e.kind, e.value
    ORDER BY e.kind, sha256(convert_to(e.value, 'UTF8')), e.value;
    RETURN NEW;
END;
$$;


--
-- Name: valid_artist_discography_release_mbids(jsonb); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.valid_artist_discography_release_mbids(value jsonb) RETURNS boolean
    LANGUAGE sql IMMUTABLE STRICT
    AS $_$
    SELECT CASE WHEN jsonb_typeof(value) <> 'array' THEN false ELSE
        NOT EXISTS (
            SELECT 1
            FROM (
                SELECT item, lag(item #>> '{}') OVER (ORDER BY ordinal) AS previous
                FROM jsonb_array_elements(value) WITH ORDINALITY AS entries(item, ordinal)
            ) AS ordered
            WHERE jsonb_typeof(item) <> 'string'
               OR (item #>> '{}') !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
               OR previous COLLATE "C" >= (item #>> '{}') COLLATE "C"
        )
    END;
$_$;


--
-- Name: valid_library_deletion_residual(jsonb, text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.valid_library_deletion_residual(snapshot jsonb, operation_state text) RETURNS boolean
    LANGUAGE plpgsql IMMUTABLE
    AS $$
DECLARE residual_id text;
BEGIN
    IF NOT public.valid_library_deletion_uuid_array(snapshot->'residual_publication_ids') THEN
        RETURN false;
    END IF;
    IF operation_state = 'succeeded' AND jsonb_array_length(snapshot->'residual_publication_ids') <> 0 THEN
        RETURN false;
    END IF;
    FOR residual_id IN SELECT jsonb_array_elements_text(snapshot->'residual_publication_ids') LOOP
        IF NOT (snapshot->'scope'->'publication_ids' @> jsonb_build_array(residual_id)) THEN
            RETURN false;
        END IF;
    END LOOP;
    RETURN true;
END;
$$;


--
-- Name: valid_library_deletion_uuid_array(jsonb); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.valid_library_deletion_uuid_array(values_json jsonb) RETURNS boolean
    LANGUAGE plpgsql IMMUTABLE
    AS $_$
BEGIN
    IF jsonb_typeof(values_json) IS DISTINCT FROM 'array' THEN
        RETURN false;
    END IF;
    RETURN NOT EXISTS (
        SELECT 1 FROM jsonb_array_elements(values_json) AS item(value)
        WHERE jsonb_typeof(item.value) IS DISTINCT FROM 'string'
           OR (item.value #>> '{}') !~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
    );
END;
$_$;


--
-- Name: valid_source_cleanup_explicit_retry_binding(jsonb, uuid, integer, bigint, uuid, uuid, uuid, uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.valid_source_cleanup_explicit_retry_binding(b jsonb, op_id uuid, app_attempt integer, job_id bigint, claim_id uuid, pos_id uuid, retry_epoch uuid, generation uuid) RETURNS boolean
    LANGUAGE sql IMMUTABLE
    AS $_$
    SELECT CASE WHEN jsonb_typeof(b)='object' THEN COALESCE(
        b ?& ARRAY['version','original_operation_id','original_application_attempt','original_river_job_id','original_river_attempt',
            'original_river_kind','original_claim_uuid','original_boot_uuid','original_delivery_token','original_claim_state',
            'epoch','position_id','publication_generation','items']
        AND b - ARRAY['version','original_operation_id','original_application_attempt','original_river_job_id','original_river_attempt',
            'original_river_kind','original_claim_uuid','original_boot_uuid','original_delivery_token','original_claim_state',
            'epoch','position_id','publication_generation','items'] = '{}'::jsonb
        AND jsonb_typeof(b->'version')='number' AND b->>'version'='1'
        AND jsonb_typeof(b->'original_operation_id')='string' AND b->>'original_operation_id'=op_id::text AND op_id<>'00000000-0000-0000-0000-000000000000'::uuid
        AND CASE WHEN jsonb_typeof(b->'original_application_attempt')='number' THEN (b->>'original_application_attempt')::numeric=app_attempt AND app_attempt>0 ELSE false END
        AND CASE WHEN jsonb_typeof(b->'original_river_job_id')='number' THEN (b->>'original_river_job_id')::numeric=job_id AND job_id>0 ELSE false END
        AND CASE WHEN jsonb_typeof(b->'original_river_attempt')='number' THEN (b->>'original_river_attempt')::numeric>0 AND (b->>'original_river_attempt')::numeric=trunc((b->>'original_river_attempt')::numeric) ELSE false END
        AND jsonb_typeof(b->'original_river_kind')='string' AND b->>'original_river_kind'='cleanup_publication_sources_v1'
        AND jsonb_typeof(b->'original_claim_uuid')='string' AND b->>'original_claim_uuid'=claim_id::text
        AND jsonb_typeof(b->'original_boot_uuid')='string' AND (b->>'original_boot_uuid') ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
        AND b->>'original_boot_uuid'<>'00000000-0000-0000-0000-000000000000'
        AND jsonb_typeof(b->'original_delivery_token')='string' AND b->>'original_delivery_token'<>''
        AND jsonb_typeof(b->'original_claim_state')='string' AND b->>'original_claim_state'='recovery_required'
        AND jsonb_typeof(b->'epoch')='string' AND b->>'epoch'=retry_epoch::text AND retry_epoch<>'00000000-0000-0000-0000-000000000000'::uuid
        AND jsonb_typeof(b->'position_id')='string' AND b->>'position_id'=pos_id::text AND pos_id<>'00000000-0000-0000-0000-000000000000'::uuid
        AND jsonb_typeof(b->'publication_generation')='string' AND b->>'publication_generation'=generation::text AND generation<>'00000000-0000-0000-0000-000000000000'::uuid
        AND CASE WHEN jsonb_typeof(b->'items')='array' THEN jsonb_array_length(b->'items')>0
        AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(b->'items') AS elements(item)
            WHERE CASE WHEN jsonb_typeof(item)='object' THEN
                  NOT item ?& ARRAY['item_id','state','safe_error','source_snapshot','borrower_revision','mutation_claim_uuid',
                   'mutation_started_at','mutation_completed_at','owner_uuid','source_root_id','source_location_id','work_id']
               OR item - ARRAY['item_id','state','safe_error','source_snapshot','borrower_revision','mutation_claim_uuid',
                   'mutation_started_at','mutation_completed_at','owner_uuid','source_root_id','source_location_id','work_id'] <> '{}'::jsonb
               OR jsonb_typeof(item->'item_id') IS DISTINCT FROM 'string' OR (item->>'item_id') !~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
               OR jsonb_typeof(item->'state') IS DISTINCT FROM 'string' OR item->>'state' NOT IN ('claimed','recovery_required')
               OR jsonb_typeof(item->'safe_error') NOT IN ('string','null')
               OR jsonb_typeof(item->'source_snapshot') IS DISTINCT FROM 'object' OR item->'source_snapshot'='{}'::jsonb
               OR jsonb_typeof(item->'borrower_revision') IS DISTINCT FROM 'string' OR (item->>'borrower_revision') !~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
               OR jsonb_typeof(item->'mutation_claim_uuid') NOT IN ('string','null')
               OR jsonb_typeof(item->'mutation_started_at') NOT IN ('string','null')
               OR jsonb_typeof(item->'mutation_completed_at') NOT IN ('string','null')
               OR jsonb_typeof(item->'owner_uuid') IS DISTINCT FROM 'string' OR (item->>'owner_uuid') !~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
               OR jsonb_typeof(item->'source_root_id') IS DISTINCT FROM 'string' OR (item->>'source_root_id') !~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
               OR jsonb_typeof(item->'source_location_id') IS DISTINCT FROM 'string' OR (item->>'source_location_id') !~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
               OR jsonb_typeof(item->'work_id') IS DISTINCT FROM 'string' OR (item->>'work_id') !~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
               ELSE true END)
        ELSE false END
    , false) ELSE false END
$_$;


--
-- Name: validate_matching_run_retirement_authorization(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.validate_matching_run_retirement_authorization() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    operation_row operation%ROWTYPE;
    acquisition_version integer;
BEGIN
    PERFORM pg_advisory_xact_lock_shared(1297371734, 3);
    PERFORM pg_advisory_xact_lock(1297371734, 4);
    PERFORM pg_advisory_xact_lock_shared(hashtext('musicbrainz-config'));
    IF NEW.transaction_id <> pg_current_xact_id() THEN
        RAISE EXCEPTION 'matching run retirement authorization must belong to this transaction';
    END IF;
    IF NEW.authorized_at <> transaction_timestamp() THEN
        RAISE EXCEPTION 'matching run retirement authorization timestamp must equal transaction_timestamp()';
    END IF;
    IF NEW.cleanup_cutoff > transaction_timestamp() - interval '24 hours' THEN
        RAISE EXCEPTION 'matching run retirement cleanup cutoff exceeds the 24-hour eligibility boundary';
    END IF;
    SELECT operation.* INTO operation_row
      FROM matching_run run JOIN operation ON operation.id = run.operation_id
     WHERE run.id = NEW.run_id FOR UPDATE OF run, operation;
    IF NOT FOUND OR operation_row.kind <> 'matching_evaluation_v1' THEN
        RAISE EXCEPTION 'matching run is not eligible for proof retirement';
    END IF;
    SELECT intent_version INTO acquisition_version FROM matching_acquisition WHERE run_id=NEW.run_id;

    IF EXISTS (SELECT 1 FROM matching_apply_request request
                JOIN publication_automatic_album album ON album.receipt_operation_id=request.apply_operation_id
               WHERE request.parent_run_id=NEW.run_id) THEN
        RAISE EXCEPTION 'matching run still authorizes automatic album publication';
    END IF;

    IF NEW.authorization_kind = 'obsolete_quiesced' THEN
        IF acquisition_version IS NULL OR acquisition_version NOT IN (2,3)
           OR operation_row.state NOT IN ('queued','running','failed')
           OR NOT EXISTS (SELECT 1 FROM matching_run run WHERE run.id=NEW.run_id
                            AND run.quiesced_at IS NOT NULL AND run.quiesced_at < NEW.cleanup_cutoff
                            AND run.active_river_job_id IS NULL AND run.active_river_attempt IS NULL AND run.active_execution_epoch IS NULL)
           OR NOT EXISTS (SELECT 1 FROM matching_run_target target
                           JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
                           WHERE target.run_id=NEW.run_id AND generation.high_water > target.target_generation
                             AND generation.current_run_id IS DISTINCT FROM NEW.run_id)
           OR EXISTS (SELECT 1 FROM incoming_matching_generation generation WHERE generation.current_run_id=NEW.run_id)
            OR EXISTS (SELECT 1 FROM incoming_match_evaluation evaluation
                        WHERE evaluation.target_run_id=NEW.run_id)
           OR EXISTS (SELECT 1 FROM matching_delivery delivery WHERE delivery.run_id=NEW.run_id AND delivery.consumed_at IS NULL)
           OR EXISTS (SELECT 1 FROM matching_delivery delivery JOIN river_job job ON job.id=delivery.river_job_id
                       WHERE delivery.run_id=NEW.run_id
                         AND job.state IN ('available','pending','running','retryable','scheduled'))
           OR EXISTS (SELECT 1 FROM matching_apply_request request
                       LEFT JOIN operation child ON child.id=request.apply_operation_id
                       LEFT JOIN river_job job ON job.id=child.river_job_id
                       WHERE request.parent_run_id=NEW.run_id AND
                         (child.id IS NULL OR child.state NOT IN ('succeeded','failed') OR child.finished_at IS NULL
                          OR child.finished_at >= NEW.cleanup_cutoff OR child.state IN ('queued','running')
                          OR job.state IN ('available','pending','running','retryable','scheduled')))
           OR EXISTS (SELECT 1 FROM matching_provider_dependency dependency
                       LEFT JOIN operation child ON child.id=dependency.request_id
                       LEFT JOIN river_job job ON job.id=child.river_job_id
                       WHERE dependency.parent_run_id=NEW.run_id AND
                         (dependency.terminal_outcome IS NULL OR child.id IS NULL
                          OR child.state NOT IN ('succeeded','failed') OR child.finished_at IS NULL
                          OR child.finished_at >= NEW.cleanup_cutoff OR child.state IN ('queued','running')
                          OR job.state IN ('available','pending','running','retryable','scheduled')))
           OR EXISTS (SELECT 1 FROM river_job job WHERE job.id=operation_row.river_job_id
                       AND job.state IN ('available','pending','running','retryable','scheduled'))
           OR EXISTS (SELECT 1 FROM matching_run run JOIN river_job job ON job.id=run.current_river_job_id
                       WHERE run.id=NEW.run_id
                         AND job.state IN ('available','pending','running','retryable','scheduled'))
        THEN
            RAISE EXCEPTION 'quiesced matching run is not eligible for obsolete-proof retirement';
        END IF;
        RETURN NEW;
    END IF;

    IF operation_row.state <> 'succeeded' OR operation_row.finished_at IS NULL
       OR operation_row.finished_at >= NEW.cleanup_cutoff
       OR acquisition_version IS DISTINCT FROM 3
       OR EXISTS (SELECT 1 FROM matching_run run WHERE run.id=NEW.run_id AND run.state <> 'succeeded')
       OR EXISTS (SELECT 1 FROM incoming_matching_generation generation WHERE generation.current_run_id=NEW.run_id)
        OR EXISTS (SELECT 1 FROM incoming_match_evaluation evaluation
                    WHERE evaluation.target_run_id=NEW.run_id)
       OR EXISTS (SELECT 1 FROM matching_apply_request request JOIN operation child ON child.id=request.apply_operation_id
                   WHERE request.parent_run_id=NEW.run_id AND
                     (child.state <> 'succeeded' OR child.finished_at IS NULL OR child.finished_at >= NEW.cleanup_cutoff
                      OR child.state IN ('queued','running') OR EXISTS (SELECT 1 FROM river_job job WHERE job.id=child.river_job_id
                          AND job.state IN ('available','pending','running','retryable','scheduled'))))
       OR EXISTS (SELECT 1 FROM matching_provider_dependency dependency JOIN operation child ON child.id=dependency.request_id
                   WHERE dependency.parent_run_id=NEW.run_id AND
                     (dependency.terminal_outcome IS NULL OR child.state NOT IN ('succeeded','failed') OR child.finished_at IS NULL
                      OR child.finished_at >= NEW.cleanup_cutoff OR child.state IN ('queued','running')
                      OR EXISTS (SELECT 1 FROM river_job job WHERE job.id=child.river_job_id
                                 AND job.state IN ('available','pending','running','retryable','scheduled'))))
       OR EXISTS (SELECT 1 FROM river_job job WHERE job.id=operation_row.river_job_id
                   AND job.state IN ('available','pending','running','retryable','scheduled'))
       OR EXISTS (SELECT 1 FROM matching_delivery delivery WHERE delivery.run_id=NEW.run_id AND delivery.consumed_at IS NULL)
    THEN
        RAISE EXCEPTION 'matching run is not eligible for proof retirement';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: validate_media_probe_cache_association(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.validate_media_probe_cache_association() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    canonical_size bigint;
    result_size bigint;
    result_version text;
    result_policy integer;
BEGIN
    NEW.ffprobe_version_sha256 := sha256(convert_to(NEW.ffprobe_version, 'UTF8'));
    SELECT size_bytes INTO canonical_size FROM media_variant WHERE source_sha256 = NEW.source_sha256;
    SELECT size_bytes, ffprobe_version, analysis_policy_version
      INTO result_size, result_version, result_policy
      FROM media_variant WHERE id = NEW.result_id;
    IF canonical_size IS NULL OR result_size IS NULL OR canonical_size <> result_size
       OR result_version IS DISTINCT FROM NEW.ffprobe_version
       OR result_policy IS DISTINCT FROM NEW.analysis_policy_version THEN
        RAISE EXCEPTION 'probe cache association does not match digest size, version and policy';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: validate_source_cleanup_frontier_transfer_proof(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.validate_source_cleanup_frontier_transfer_proof() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE canonical jsonb;
BEGIN
  IF NEW.transaction_id IS DISTINCT FROM txid_current() THEN
    RAISE EXCEPTION 'source cleanup transfer proof is transaction-scoped' USING ERRCODE='23514';
  END IF;
  canonical := public.compute_source_cleanup_frontier_transfer_proof(NEW.original_operation_id,NEW.recovery_operation_id);
  IF NEW.proof IS DISTINCT FROM canonical THEN
    RAISE EXCEPTION 'source cleanup transfer proof is not canonical' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END $$;




--
-- Name: app_setting; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.app_setting (
    setting_name text NOT NULL,
    setting_value text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: artist_discography_checkpoint; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.artist_discography_checkpoint (
    owner_kind text NOT NULL,
    owner_id uuid NOT NULL,
    provider_source_id uuid NOT NULL,
    configuration_identity text NOT NULL,
    artist_mbid uuid NOT NULL,
    release_total integer NOT NULL,
    next_offset integer NOT NULL,
    release_keys jsonb NOT NULL,
    release_hints jsonb NOT NULL,
    CONSTRAINT artist_discography_checkpoint_check CHECK (((next_offset >= 0) AND (next_offset <= release_total))),
    CONSTRAINT artist_discography_checkpoint_owner_kind_check CHECK ((owner_kind = ANY (ARRAY['operation'::text, 'inline'::text]))),
    CONSTRAINT artist_discography_checkpoint_release_hints_check CHECK (
CASE
    WHEN ((jsonb_typeof(release_hints) = 'array'::text) AND (jsonb_typeof(release_keys) = 'array'::text)) THEN (jsonb_array_length(release_hints) = jsonb_array_length(release_keys))
    ELSE false
END),
    CONSTRAINT artist_discography_checkpoint_release_keys_check CHECK ((jsonb_typeof(release_keys) = 'array'::text)),
    CONSTRAINT artist_discography_checkpoint_release_total_check CHECK ((release_total >= 0))
);


--
-- Name: artist_search_revision; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.artist_search_revision (
    run_id uuid NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    last_writer xid8 DEFAULT pg_current_xact_id() NOT NULL,
    base_revision bigint DEFAULT 0 NOT NULL
);


--
-- Name: automatic_publication_outcome; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.automatic_publication_outcome (
    apply_operation_id uuid NOT NULL,
    output_epoch uuid NOT NULL,
    release_id uuid NOT NULL,
    position_id uuid NOT NULL,
    state text NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    warning text DEFAULT ''::text NOT NULL,
    publication_operation_id uuid,
    recorded_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT automatic_publication_outcome_check CHECK (((state = 'admitted'::text) = (publication_operation_id IS NOT NULL))),
    CONSTRAINT automatic_publication_outcome_check1 CHECK (((state = 'blocked'::text) = (reason <> ''::text))),
    CONSTRAINT automatic_publication_outcome_state_check CHECK ((state = ANY (ARRAY['admitted'::text, 'superseded'::text, 'blocked'::text])))
);


--
-- Name: catalog_edge_revision; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.catalog_edge_revision (
    scope text NOT NULL,
    owner_id uuid NOT NULL,
    revision bigint NOT NULL,
    last_writer xid8 DEFAULT pg_current_xact_id() NOT NULL,
    base_revision bigint NOT NULL,
    CONSTRAINT catalog_edge_revision_base_revision_check CHECK ((base_revision > 0)),
    CONSTRAINT catalog_edge_revision_revision_check CHECK ((revision > 0)),
    CONSTRAINT catalog_edge_revision_scope_check CHECK ((scope = ANY (ARRAY['edition'::text, 'recording_binding'::text, 'recording_positions'::text, 'provider_release'::text, 'provider_recording'::text, 'provider_track'::text, 'track_binding'::text, 'release_layout'::text, 'recording_layout'::text, 'track_layout'::text])))
);


--
-- Name: catalog_edge_revision_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.catalog_edge_revision_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: cover_art_archive_image; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.cover_art_archive_image (
    release_mbid uuid NOT NULL,
    image_id text NOT NULL,
    "position" integer DEFAULT 0 NOT NULL,
    front boolean DEFAULT false NOT NULL,
    back boolean DEFAULT false NOT NULL,
    types jsonb DEFAULT '[]'::jsonb NOT NULL,
    comment text DEFAULT ''::text NOT NULL,
    thumbnail_url text DEFAULT ''::text NOT NULL,
    listed boolean DEFAULT true NOT NULL,
    data bytea,
    mime text,
    sha256 bytea,
    size_bytes bigint,
    downloaded_at timestamp with time zone,
    download_error text,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    original_mime text,
    CONSTRAINT cover_art_archive_image_data_check CHECK ((((original_mime IS NULL) AND (((data IS NULL) AND (mime IS NULL) AND (sha256 IS NULL) AND (size_bytes IS NULL) AND (downloaded_at IS NULL)) OR ((data IS NOT NULL) AND (octet_length(data) > 0) AND (mime IS NOT NULL) AND (mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text])) AND (sha256 IS NOT NULL) AND (octet_length(sha256) = 32) AND (sha256 = sha256(data)) AND (size_bytes IS NOT NULL) AND (size_bytes = octet_length(data)) AND (size_bytes > 0) AND (downloaded_at IS NOT NULL)))) OR ((original_mime IS NOT NULL) AND (original_mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text])) AND (data IS NOT NULL) AND (octet_length(data) > 0) AND (mime IS NOT NULL) AND (mime = original_mime) AND (sha256 IS NOT NULL) AND (octet_length(sha256) = 32) AND (sha256 = sha256(data)) AND (size_bytes IS NOT NULL) AND (size_bytes = octet_length(data)) AND (size_bytes > 0) AND (downloaded_at IS NOT NULL)))),
    CONSTRAINT cover_art_archive_image_download_error_check CHECK (((download_error IS NULL) OR (length(download_error) > 0))),
    CONSTRAINT cover_art_archive_image_id_check CHECK ((image_id ~ '^[1-9][0-9]*$'::text)),
    CONSTRAINT cover_art_archive_image_position_check CHECK (("position" >= 0)),
    CONSTRAINT cover_art_archive_image_types_check CHECK ((jsonb_typeof(types) = 'array'::text))
);


--
-- Name: cover_art_archive_release; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.cover_art_archive_release (
    release_mbid uuid NOT NULL,
    front_status text DEFAULT 'unchecked'::text NOT NULL,
    front_image_id text,
    front_data bytea,
    front_mime text,
    front_sha256 bytea,
    front_size_bytes bigint,
    front_checked_at timestamp with time zone,
    front_error text,
    front_absence_verified boolean DEFAULT false NOT NULL,
    gallery_status text DEFAULT 'unchecked'::text NOT NULL,
    gallery_listed_at timestamp with time zone,
    gallery_checked_at timestamp with time zone,
    gallery_error text,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    front_image_mime text,
    front_apple_music_url text,
    CONSTRAINT cover_art_archive_release_apple_front_check CHECK (((front_apple_music_url IS NULL) OR ((front_status = 'present'::text) AND (front_data IS NOT NULL)))),
    CONSTRAINT cover_art_archive_release_front_error_check CHECK (((front_error IS NULL) OR (length(front_error) > 0))),
    CONSTRAINT cover_art_archive_release_front_status_check CHECK ((front_status = ANY (ARRAY['unchecked'::text, 'present'::text, 'absent'::text]))),
    CONSTRAINT cover_art_archive_release_front_tuple_check CHECK ((((front_status = 'unchecked'::text) AND (front_image_id IS NULL) AND (front_image_mime IS NULL) AND (front_data IS NULL) AND (front_mime IS NULL) AND (front_sha256 IS NULL) AND (front_size_bytes IS NULL) AND (front_checked_at IS NULL)) OR ((front_status = 'absent'::text) AND (front_image_id IS NULL) AND (front_image_mime IS NULL) AND (front_data IS NULL) AND (front_mime IS NULL) AND (front_sha256 IS NULL) AND (front_size_bytes IS NULL) AND (front_checked_at IS NOT NULL)) OR ((front_status = 'present'::text) AND (front_checked_at IS NOT NULL) AND (((front_image_id IS NULL) AND (front_image_mime IS NULL) AND (front_data IS NOT NULL) AND (octet_length(front_data) > 0) AND (front_mime IS NOT NULL) AND (front_mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text])) AND (front_sha256 IS NOT NULL) AND (octet_length(front_sha256) = 32) AND (front_sha256 = sha256(front_data)) AND (front_size_bytes IS NOT NULL) AND (front_size_bytes = octet_length(front_data)) AND (front_size_bytes > 0)) OR ((front_image_id IS NOT NULL) AND (front_image_mime IS NOT NULL) AND (front_image_mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text])) AND (front_data IS NULL) AND (front_mime IS NULL) AND (front_sha256 IS NULL) AND (front_size_bytes IS NULL)))))),
    CONSTRAINT cover_art_archive_release_gallery_complete_check CHECK ((((gallery_status = 'unchecked'::text) AND (gallery_checked_at IS NULL)) OR ((gallery_status = 'complete'::text) AND (gallery_checked_at IS NOT NULL) AND (gallery_listed_at IS NOT NULL)))),
    CONSTRAINT cover_art_archive_release_gallery_error_check CHECK (((gallery_error IS NULL) OR (length(gallery_error) > 0))),
    CONSTRAINT cover_art_archive_release_gallery_status_check CHECK ((gallery_status = ANY (ARRAY['unchecked'::text, 'complete'::text])))
);


--
-- Name: cover_art_archive_resume; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.cover_art_archive_resume (
    release_mbid uuid NOT NULL,
    image_id text NOT NULL,
    mime text NOT NULL,
    etag text NOT NULL,
    total_size_bytes bigint NOT NULL,
    data bytea NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    generation uuid DEFAULT gen_random_uuid() NOT NULL,
    CONSTRAINT cover_art_archive_resume_data_check CHECK (((octet_length(data) > 0) AND (octet_length(data) < total_size_bytes))),
    CONSTRAINT cover_art_archive_resume_etag_check CHECK ((etag ~ '^"[^"]{1,250}"$'::text)),
    CONSTRAINT cover_art_archive_resume_image_id_check CHECK ((image_id ~ '^[1-9][0-9]*$'::text)),
    CONSTRAINT cover_art_archive_resume_mime_check CHECK ((mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text]))),
    CONSTRAINT cover_art_archive_resume_size_check CHECK (((total_size_bytes > 0) AND (total_size_bytes <= 67108864)))
);


--
-- Name: cover_art_original_request_budget; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.cover_art_original_request_budget (
    release_mbid uuid NOT NULL,
    original_id text NOT NULL,
    epoch bigint DEFAULT 1 NOT NULL,
    request_count integer DEFAULT 0 NOT NULL,
    claim_token uuid,
    claim_expires_at timestamp with time zone,
    representation_mime text,
    representation_etag text,
    representation_total_bytes bigint,
    confirmed_prefix_bytes bigint DEFAULT 0 CONSTRAINT cover_art_original_request_budg_confirmed_prefix_bytes_not_null NOT NULL,
    no_progress_streak integer DEFAULT 0 NOT NULL,
    retry_at timestamp with time zone,
    reason text,
    state text DEFAULT 'pending'::text NOT NULL,
    last_failure_reason text,
    last_failure_stage text,
    last_failure_http_status integer,
    last_failure_duration_ms integer,
    last_failure_duration_basis text,
    CONSTRAINT cover_art_original_request_budget_confirmed_prefix_bytes_check CHECK ((confirmed_prefix_bytes >= 0)),
    CONSTRAINT cover_art_original_request_budget_epoch_check CHECK ((epoch > 0)),
    CONSTRAINT cover_art_original_request_budget_no_progress_streak_check CHECK ((no_progress_streak >= 0)),
    CONSTRAINT cover_art_original_request_budget_original_id_check CHECK (((original_id = ''::text) OR ((original_id ~ '^[1-9][0-9]{0,19}$'::text) AND ((length(original_id) < 20) OR ((original_id COLLATE "C") <= '18446744073709551615'::text))))),
    CONSTRAINT cover_art_original_request_budget_release_mbid_check CHECK ((release_mbid <> '00000000-0000-0000-0000-000000000000'::uuid)),
    CONSTRAINT cover_art_original_request_budget_request_count_check CHECK (((request_count >= 0) AND (request_count <= 30))),
    CONSTRAINT cover_art_original_request_budget_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'exhausted'::text, 'succeeded'::text]))),
    CONSTRAINT cover_art_original_request_claim_shape CHECK (((claim_expires_at IS NULL) OR ((claim_token IS NOT NULL) AND (claim_token <> '00000000-0000-0000-0000-000000000000'::uuid) AND (request_count > 0) AND (state = 'pending'::text)))),
    CONSTRAINT cover_art_original_request_last_failure_shape CHECK ((((last_failure_reason IS NULL) AND (last_failure_stage IS NULL) AND (last_failure_http_status IS NULL) AND (last_failure_duration_ms IS NULL) AND (last_failure_duration_basis IS NULL)) OR ((last_failure_reason IS NOT NULL) AND (original_id <> ''::text) AND (state <> 'succeeded'::text) AND (last_failure_reason = ANY (ARRAY['http_deadline'::text, 'http_status'::text, 'network_error'::text, 'cancelled'::text, 'invalid_response'::text, 'write_error'::text, 'deadline_exceeded'::text])) AND ((last_failure_stage IS NULL) OR (last_failure_stage = ANY (ARRAY['http_request'::text, 'processing_response'::text]))) AND ((last_failure_http_status IS NULL) OR ((last_failure_http_status >= 200) AND (last_failure_http_status <= 299)) OR ((last_failure_http_status >= 400) AND (last_failure_http_status <= 599))) AND (((last_failure_duration_ms IS NULL) AND (last_failure_duration_basis IS NULL)) OR ((last_failure_duration_ms IS NOT NULL) AND (last_failure_duration_basis IS NOT NULL) AND ((last_failure_duration_ms >= 0) AND (last_failure_duration_ms <= 86400000)) AND (last_failure_duration_basis = ANY (ARRAY['http_exchange'::text, 'response_body'::text]))))))),
    CONSTRAINT cover_art_original_request_limit_shape CHECK (((request_count < 30) OR (claim_expires_at IS NOT NULL) OR (state <> 'pending'::text))),
    CONSTRAINT cover_art_original_request_witness_shape CHECK ((((representation_mime IS NULL) AND (representation_etag IS NULL) AND (representation_total_bytes IS NULL) AND (confirmed_prefix_bytes = 0)) OR ((original_id <> ''::text) AND (representation_mime IS NOT NULL) AND (representation_mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text])) AND (representation_etag IS NOT NULL) AND ((octet_length(representation_etag) >= 3) AND (octet_length(representation_etag) <= 252)) AND ((representation_etag COLLATE "C") ~ '^"[^"[:cntrl:] ]+"$'::text) AND (representation_total_bytes IS NOT NULL) AND (representation_total_bytes <= 67108864) AND (confirmed_prefix_bytes < representation_total_bytes))))
);


--
-- Name: cover_art_original_request_progress; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.cover_art_original_request_progress (
    release_mbid uuid NOT NULL,
    original_id text NOT NULL,
    mime text NOT NULL,
    etag text NOT NULL COLLATE pg_catalog."C",
    total_size_bytes bigint NOT NULL,
    confirmed_prefix_bytes bigint CONSTRAINT cover_art_original_request_prog_confirmed_prefix_bytes_not_null NOT NULL,
    CONSTRAINT cover_art_original_request_progress_check CHECK (((confirmed_prefix_bytes > 0) AND (confirmed_prefix_bytes < total_size_bytes))),
    CONSTRAINT cover_art_original_request_progress_etag_check CHECK ((((octet_length(etag) >= 3) AND (octet_length(etag) <= 252)) AND (etag ~ '^"[^"[:cntrl:] ]+"$'::text))),
    CONSTRAINT cover_art_original_request_progress_mime_check CHECK ((mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text]))),
    CONSTRAINT cover_art_original_request_progress_original_id_check CHECK ((original_id <> ''::text)),
    CONSTRAINT cover_art_original_request_progress_total_size_bytes_check CHECK ((total_size_bytes <= 67108864))
);


--
-- Name: cover_art_original_request_used_token; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.cover_art_original_request_used_token (
    release_mbid uuid NOT NULL,
    original_id text NOT NULL,
    token uuid NOT NULL,
    CONSTRAINT cover_art_original_request_used_token_token_check CHECK ((token <> '00000000-0000-0000-0000-000000000000'::uuid))
);


--
-- Name: genre_catalog; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.genre_catalog (
    singleton boolean DEFAULT true NOT NULL,
    items jsonb DEFAULT '[]'::jsonb NOT NULL,
    updated_at timestamp with time zone,
    last_attempt_at timestamp with time zone,
    last_error text,
    configuration_identity text DEFAULT ''::text NOT NULL,
    refresh_due_at timestamp with time zone,
    published_configuration_identity text,
    refresh_status text DEFAULT 'idle'::text NOT NULL,
    refresh_job_id bigint,
    refresh_operation_id uuid,
    refresh_token text,
    refresh_configuration_identity text,
    refresh_started_identity text,
    CONSTRAINT genre_catalog_items_check CHECK ((jsonb_typeof(items) = 'array'::text)),
    CONSTRAINT genre_catalog_refresh_delivery_check CHECK (((refresh_status <> ALL (ARRAY['queued'::text, 'running'::text])) OR ((refresh_job_id IS NOT NULL) AND (refresh_job_id > 0) AND (refresh_operation_id IS NOT NULL) AND (refresh_operation_id <> '00000000-0000-0000-0000-000000000000'::uuid) AND (refresh_token IS NOT NULL) AND (refresh_token <> ''::text)))),
    CONSTRAINT genre_catalog_refresh_status_check CHECK ((refresh_status = ANY (ARRAY['idle'::text, 'queued'::text, 'running'::text, 'finished'::text]))),
    CONSTRAINT genre_catalog_singleton_check CHECK (singleton)
);


--
-- Name: incoming_group; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_group (
    id uuid NOT NULL,
    manual boolean DEFAULT false NOT NULL,
    revision text NOT NULL,
    diagnostics jsonb DEFAULT '[]'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT incoming_group_diagnostics_check CHECK ((jsonb_typeof(diagnostics) = 'array'::text))
);


--
-- Name: incoming_group_matching_authority; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_group_matching_authority (
    group_id uuid NOT NULL,
    mode text NOT NULL,
    revision bigint NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT incoming_group_matching_authority_mode_check CHECK ((mode = ANY (ARRAY['automatic'::text, 'manual'::text]))),
    CONSTRAINT incoming_group_matching_authority_revision_check CHECK ((revision >= 0))
);


--
-- Name: incoming_group_member; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_group_member (
    group_id uuid NOT NULL,
    variant_id uuid NOT NULL,
    ready boolean DEFAULT true NOT NULL
);


--
-- Name: incoming_group_member_location; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_group_member_location (
    group_id uuid NOT NULL,
    variant_id uuid NOT NULL,
    source_root_id uuid NOT NULL,
    work_id uuid NOT NULL,
    location_id uuid NOT NULL,
    configured_path text NOT NULL,
    inventory_path text NOT NULL,
    relative_path text NOT NULL,
    size_bytes bigint NOT NULL,
    mtime timestamp with time zone NOT NULL,
    CONSTRAINT incoming_group_member_location_size_bytes_check CHECK ((size_bytes >= 0))
);


--
-- Name: incoming_group_return_automatic_receipt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_group_return_automatic_receipt (
    request_id uuid NOT NULL,
    group_id uuid NOT NULL,
    intent_hash text NOT NULL,
    response jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT incoming_group_return_automatic_receipt_intent_hash_check CHECK ((intent_hash ~ '^[0-9a-f]{64}$'::text))
);


--
-- Name: incoming_group_unlink_receipt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_group_unlink_receipt (
    request_id uuid NOT NULL,
    group_id uuid NOT NULL,
    intent_hash text NOT NULL,
    response jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT incoming_group_unlink_receipt_intent_hash_check CHECK ((length(intent_hash) = 64)),
    CONSTRAINT incoming_group_unlink_receipt_response_check CHECK ((jsonb_typeof(response) = 'object'::text))
);


--
-- Name: incoming_grouping_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_grouping_state (
    singleton boolean DEFAULT true NOT NULL,
    revision bigint DEFAULT 0 NOT NULL,
    needs_refresh boolean DEFAULT true NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT incoming_grouping_state_revision_check CHECK ((revision >= 0)),
    CONSTRAINT incoming_grouping_state_singleton_check CHECK (singleton)
);


--
-- Name: incoming_match_calculation_start_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.incoming_match_calculation_start_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: incoming_match_canonical_dependency; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_match_canonical_dependency (
    group_id uuid NOT NULL,
    evaluation_revision text CONSTRAINT incoming_match_canonical_dependenc_evaluation_revision_not_null NOT NULL,
    provider_source_id uuid NOT NULL,
    configuration_identity text CONSTRAINT incoming_match_canonical_depend_configuration_identity_not_null NOT NULL,
    entity_kind text NOT NULL,
    provider_key text NOT NULL,
    observed_revision bigint,
    CONSTRAINT incoming_match_canonical_dependency_check CHECK (((((observed_revision IS NULL) AND (entity_kind = ANY (ARRAY['artist'::text, 'recording'::text]))) OR (observed_revision > 0)) IS TRUE)),
    CONSTRAINT incoming_match_canonical_dependency_entity_kind_check CHECK ((entity_kind = ANY (ARRAY['artist'::text, 'release'::text, 'recording'::text, 'artist_discography'::text]))),
    CONSTRAINT incoming_match_canonical_dependency_provider_key_check CHECK (((provider_key ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text) AND (provider_key <> '00000000-0000-0000-0000-000000000000'::text)))
);


--
-- Name: incoming_match_evaluation; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_match_evaluation (
    group_id uuid NOT NULL,
    group_revision text NOT NULL,
    groups_revision text NOT NULL,
    grouping_epoch bigint NOT NULL,
    policy_version text NOT NULL,
    provider_source_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    provider_configuration_identity text CONSTRAINT incoming_match_evaluation_provider_configuration_ident_not_null NOT NULL,
    provider_namespace text,
    provider_endpoint text,
    cache_key text,
    cache_revision text,
    provider_snapshot_revision text,
    provider_fences jsonb,
    evaluated_at timestamp with time zone DEFAULT now() NOT NULL,
    evaluation_revision text,
    evaluation_evidence jsonb DEFAULT '{}'::jsonb NOT NULL,
    matching_authority_mode text DEFAULT 'automatic'::text NOT NULL,
    matching_authority_revision bigint DEFAULT 0 NOT NULL,
    fence_version integer DEFAULT 1 NOT NULL,
    target_run_id uuid,
    target_capture jsonb,
    target_capture_digest bytea,
    canonical_dependencies jsonb,
    canonical_review_stale boolean DEFAULT false NOT NULL,
    result_kind text DEFAULT 'legacy'::text NOT NULL,
    calc_order bigint,
    current_artist_input jsonb,
    current_fallback_input jsonb,
    CONSTRAINT incoming_match_evaluation_canonical_dependencies_check CHECK (((canonical_dependencies IS NULL) OR (jsonb_typeof(canonical_dependencies) = 'object'::text))),
    CONSTRAINT incoming_match_evaluation_evaluation_evidence_check CHECK ((jsonb_typeof(evaluation_evidence) = 'object'::text)),
    CONSTRAINT incoming_match_evaluation_grouping_epoch_check CHECK ((grouping_epoch >= 0)),
    CONSTRAINT incoming_match_evaluation_matching_authority_mode_check CHECK ((matching_authority_mode = ANY (ARRAY['automatic'::text, 'manual_review'::text]))),
    CONSTRAINT incoming_match_evaluation_matching_authority_revision_check CHECK ((matching_authority_revision >= 0)),
    CONSTRAINT incoming_match_evaluation_policy_version_check CHECK ((length(btrim(policy_version)) > 0)),
    CONSTRAINT incoming_match_evaluation_provider_fences_check CHECK ((jsonb_typeof(provider_fences) = 'object'::text)),
    CONSTRAINT incoming_match_evaluation_provider_snapshot_revision_check CHECK ((length(btrim(provider_snapshot_revision)) > 0)),
    CONSTRAINT incoming_match_evaluation_result_kind_check CHECK (((((result_kind = 'legacy'::text) AND (fence_version = ANY (ARRAY[1, 2])) AND (provider_fences IS NOT NULL) AND (calc_order IS NULL) AND (current_artist_input IS NULL) AND (current_fallback_input IS NULL)) OR ((result_kind = 'artist_current_v1'::text) AND (fence_version = 3) AND (calc_order > 0) AND (length(btrim(evaluation_revision)) > 0) AND (current_fallback_input IS NULL) AND (jsonb_typeof(current_artist_input) = 'object'::text) AND (jsonb_typeof((current_artist_input -> 'release_ids'::text)) = 'array'::text) AND (jsonb_typeof((current_artist_input -> 'active_group_revision'::text)) = 'string'::text) AND (length(btrim((current_artist_input ->> 'active_group_revision'::text))) > 0) AND ((current_artist_input ->> 'target_sha256'::text) ~ '^[0-9a-f]{64}$'::text) AND ((current_artist_input ->> 'effective_graph_sha256'::text) ~ '^[0-9a-f]{64}$'::text) AND (provider_fences IS NULL) AND (cache_key IS NULL) AND (cache_revision IS NULL) AND (provider_snapshot_revision IS NULL) AND (canonical_dependencies IS NULL) AND (NOT canonical_review_stale)) OR ((result_kind = 'fallback_current_v1'::text) AND (fence_version = 3) AND (calc_order > 0) AND (length(btrim(evaluation_revision)) > 0) AND (current_artist_input IS NULL) AND (jsonb_typeof(current_fallback_input) = 'object'::text) AND (jsonb_typeof((current_fallback_input -> 'active_group_revision'::text)) = 'string'::text) AND (length(btrim((current_fallback_input ->> 'active_group_revision'::text))) > 0) AND ((current_fallback_input ->> 'target_sha256'::text) ~ '^[0-9a-f]{64}$'::text) AND ((current_fallback_input ->> 'plan_sha256'::text) ~ '^[0-9a-f]{64}$'::text) AND (jsonb_typeof((current_fallback_input -> 'scored_stages'::text)) = 'array'::text) AND (jsonb_typeof((current_fallback_input -> 'selected_stage_index'::text)) = ANY (ARRAY['number'::text, 'null'::text])) AND
CASE (current_fallback_input ->> 'completion'::text)
    WHEN 'exhausted'::text THEN (jsonb_typeof((current_fallback_input -> 'terminal_inventory'::text)) = 'object'::text)
    WHEN 'full_edition'::text THEN (jsonb_typeof((current_fallback_input -> 'terminal_inventory'::text)) = 'null'::text)
    WHEN 'no_query'::text THEN (jsonb_typeof((current_fallback_input -> 'terminal_inventory'::text)) = 'null'::text)
    ELSE false
END AND (provider_fences IS NULL) AND (cache_key IS NULL) AND (cache_revision IS NULL) AND (provider_snapshot_revision IS NULL) AND (canonical_dependencies IS NULL) AND (NOT canonical_review_stale))) IS TRUE)),
    CONSTRAINT incoming_match_evaluation_target_capture_digest_length CHECK (((target_capture_digest IS NULL) OR (octet_length(target_capture_digest) = 32))),
    CONSTRAINT incoming_match_evaluation_target_capture_pair CHECK (((target_capture IS NULL) = (target_capture_digest IS NULL))),
    CONSTRAINT incoming_match_evaluation_target_fence CHECK ((((fence_version = 1) AND (target_run_id IS NULL) AND (target_capture IS NULL) AND (target_capture_digest IS NULL)) OR ((fence_version = 2) AND (target_run_id IS NOT NULL) AND (target_capture IS NOT NULL) AND (target_capture_digest IS NOT NULL)) OR ((fence_version = 3) AND (target_run_id IS NOT NULL) AND (target_capture IS NULL) AND (target_capture_digest IS NULL))))
);


--
-- Name: incoming_match_evaluation_location; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_match_evaluation_location (
    group_id uuid NOT NULL,
    file_member_id uuid NOT NULL,
    source_root_id uuid NOT NULL,
    location_id uuid NOT NULL,
    configured_path text NOT NULL,
    inventory_path text NOT NULL,
    relative_path text NOT NULL,
    size_bytes bigint NOT NULL,
    mtime timestamp with time zone NOT NULL,
    CONSTRAINT incoming_match_evaluation_location_size_bytes_check CHECK ((size_bytes >= 0))
);


--
-- Name: incoming_match_evaluation_member; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_match_evaluation_member (
    group_id uuid NOT NULL,
    file_member_id uuid NOT NULL,
    work_id uuid NOT NULL,
    source_sha256 bytea,
    CONSTRAINT incoming_match_evaluation_member_source_sha256_check CHECK (((source_sha256 IS NULL) OR (octet_length(source_sha256) = 32)))
);


--
-- Name: incoming_matching_automatic_admission; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_matching_automatic_admission (
    fingerprint bytea NOT NULL,
    original_run_id uuid NOT NULL,
    original_operation_id uuid CONSTRAINT incoming_matching_automatic_admi_original_operation_id_not_null NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT incoming_matching_automatic_admission_fingerprint_check CHECK ((octet_length(fingerprint) = 32))
);


--
-- Name: incoming_matching_generation; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_matching_generation (
    group_id uuid NOT NULL,
    high_water bigint DEFAULT 0 NOT NULL,
    current_run_id uuid,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    requested_generation bigint DEFAULT 0 NOT NULL,
    reconciled_generation bigint DEFAULT 0 NOT NULL,
    committed_current_artist_order bigint DEFAULT 0 CONSTRAINT incoming_matching_generatio_committed_current_artist_o_not_null NOT NULL,
    CONSTRAINT incoming_matching_generation_artist_order_check CHECK ((committed_current_artist_order >= 0)),
    CONSTRAINT incoming_matching_generation_high_water_check CHECK ((high_water >= 0)),
    CONSTRAINT incoming_matching_generation_reconciled_generation_check CHECK ((reconciled_generation >= 0)),
    CONSTRAINT incoming_matching_generation_reconciled_lte_requested CHECK ((reconciled_generation <= requested_generation)),
    CONSTRAINT incoming_matching_generation_requested_generation_check CHECK ((requested_generation >= 0))
);


--
-- Name: incoming_matching_reconcile_event; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_matching_reconcile_event (
    id uuid NOT NULL,
    source_operation_id uuid,
    source_attempt integer,
    reason text NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    registered_job_id bigint,
    delivery_epoch bigint DEFAULT 0 NOT NULL,
    highest_delivery_attempt integer DEFAULT 0 CONSTRAINT incoming_matching_reconcile_e_highest_delivery_attempt_not_null NOT NULL,
    delivery_claimed boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    dispatched_at timestamp with time zone,
    completed_at timestamp with time zone,
    CONSTRAINT incoming_matching_reconcile_even_highest_delivery_attempt_check CHECK ((highest_delivery_attempt >= 0)),
    CONSTRAINT incoming_matching_reconcile_event_check CHECK ((((state = 'pending'::text) AND (registered_job_id IS NULL) AND (dispatched_at IS NULL)) OR ((state = ANY (ARRAY['dispatched'::text, 'done'::text])) AND (registered_job_id IS NOT NULL) AND (dispatched_at IS NOT NULL)))),
    CONSTRAINT incoming_matching_reconcile_event_check1 CHECK (((state = 'done'::text) = (completed_at IS NOT NULL))),
    CONSTRAINT incoming_matching_reconcile_event_delivery_epoch_check CHECK ((delivery_epoch >= 0)),
    CONSTRAINT incoming_matching_reconcile_event_origin_check CHECK ((((reason = ANY (ARRAY['analysis_success'::text, 'scan_success'::text])) AND (source_operation_id IS NOT NULL) AND (source_attempt IS NOT NULL) AND (source_attempt > 0)) OR ((reason = ANY (ARRAY['startup'::text, 'current'::text])) AND (source_operation_id IS NULL) AND (source_attempt IS NULL)))),
    CONSTRAINT incoming_matching_reconcile_event_reason_check CHECK ((reason = ANY (ARRAY['analysis_success'::text, 'scan_success'::text, 'startup'::text, 'current'::text]))),
    CONSTRAINT incoming_matching_reconcile_event_source_attempt_check CHECK ((source_attempt > 0)),
    CONSTRAINT incoming_matching_reconcile_event_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'dispatched'::text, 'done'::text])))
);


--
-- Name: library_artist_photo; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.library_artist_photo (
    config_identity text NOT NULL,
    artist_mbid uuid NOT NULL,
    image_url text NOT NULL,
    source_url text NOT NULL,
    author text DEFAULT ''::text NOT NULL,
    license text NOT NULL,
    license_url text,
    image_data bytea NOT NULL,
    image_mime text NOT NULL,
    image_sha256 bytea NOT NULL,
    image_size_bytes bigint NOT NULL,
    image_width integer NOT NULL,
    image_height integer NOT NULL,
    original_data bytea,
    original_mime text,
    original_sha256 bytea,
    original_size_bytes bigint,
    fetched_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    provider text DEFAULT 'wikimedia_commons'::text NOT NULL,
    CONSTRAINT library_artist_photo_config_identity_check CHECK (((config_identity = btrim(config_identity)) AND (length(config_identity) > 0))),
    CONSTRAINT library_artist_photo_data_check CHECK (((octet_length(image_data) > 0) AND (octet_length(image_data) <= 1048576) AND (image_mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text, 'image/webp'::text, 'image/gif'::text])) AND (octet_length(image_sha256) = 32) AND (image_sha256 = sha256(image_data)) AND (image_size_bytes = octet_length(image_data)) AND (image_width > 0) AND (image_width <= 400) AND (image_height > 0) AND (image_height <= 400))),
    CONSTRAINT library_artist_photo_image_url_check CHECK ((((provider = 'wikimedia_commons'::text) AND (image_url ~ '^https://(upload|thumb)\.wikimedia\.org/wikipedia/commons/'::text)) OR ((provider = 'apple_music'::text) AND (image_url ~ '^https://music\.apple\.com/'::text)))),
    CONSTRAINT library_artist_photo_license_check CHECK (((license = btrim(license)) AND ((provider = 'apple_music'::text) OR (length(license) > 0)))),
    CONSTRAINT library_artist_photo_license_url_check CHECK (((license_url IS NULL) OR ((provider = 'wikimedia_commons'::text) AND (license_url ~ '^https://creativecommons\.org/(licenses|publicdomain)/'::text)))),
    CONSTRAINT library_artist_photo_original_check CHECK ((((original_data IS NULL) AND (original_mime IS NULL) AND (original_sha256 IS NULL) AND (original_size_bytes IS NULL)) OR ((original_data IS NOT NULL) AND (original_mime IS NOT NULL) AND (original_sha256 IS NOT NULL) AND (original_size_bytes IS NOT NULL) AND (octet_length(original_data) > 0) AND (octet_length(original_data) <= 16777216) AND (original_mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text, 'image/webp'::text, 'image/gif'::text])) AND (octet_length(original_sha256) = 32) AND (original_sha256 = sha256(original_data)) AND (original_size_bytes = octet_length(original_data))))),
    CONSTRAINT library_artist_photo_provider_check CHECK ((provider = ANY (ARRAY['wikimedia_commons'::text, 'apple_music'::text]))),
    CONSTRAINT library_artist_photo_source_url_check CHECK ((((provider = 'wikimedia_commons'::text) AND (source_url ~ '^https://commons\.wikimedia\.org/wiki/File:'::text)) OR ((provider = 'apple_music'::text) AND (source_url ~ '^https://music\.apple\.com/'::text))))
);


--
-- Name: library_artwork_delivery; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.library_artwork_delivery (
    river_job_id bigint NOT NULL,
    job_kind text NOT NULL,
    job_args jsonb NOT NULL,
    priority integer NOT NULL,
    renew_on_failure boolean DEFAULT false NOT NULL,
    gallery_image_ids jsonb,
    gallery_cursor integer DEFAULT '-1'::integer NOT NULL,
    front_attempted boolean DEFAULT false NOT NULL,
    front_prepared boolean DEFAULT false NOT NULL,
    selected_image_id text,
    selected_attempted_at timestamp with time zone,
    committed_attempted_at timestamp with time zone,
    continuation_owed boolean DEFAULT false NOT NULL,
    next_wake_at timestamp with time zone,
    CONSTRAINT library_artwork_delivery_job_kind_check CHECK ((job_kind = ANY (ARRAY['library_artist_photo_v1'::text, 'library_edition_artwork_v1'::text]))),
    CONSTRAINT library_artwork_delivery_priority_check CHECK (((priority >= 1) AND (priority <= 4))),
    CONSTRAINT library_artwork_front_preparation CHECK (((NOT front_prepared) OR front_attempted)),
    CONSTRAINT library_artwork_gallery_cursor CHECK (((gallery_cursor >= '-1'::integer) AND ((gallery_image_ids IS NOT NULL) OR (gallery_cursor = '-1'::integer)) AND ((gallery_image_ids IS NULL) OR ((jsonb_typeof(gallery_image_ids) = 'array'::text) AND (jsonb_array_length(gallery_image_ids) <= 500) AND (gallery_cursor < jsonb_array_length(gallery_image_ids)))))),
    CONSTRAINT library_artwork_gallery_selection CHECK (((selected_image_id IS NULL) = (selected_attempted_at IS NULL)))
);


--
-- Name: library_recording_search_result; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.library_recording_search_result (
    operation_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    provider_source_id uuid NOT NULL,
    configuration_identity text NOT NULL,
    cache_key text NOT NULL,
    payload jsonb NOT NULL,
    CONSTRAINT library_recording_search_result_payload_check CHECK ((jsonb_typeof(payload) = 'object'::text))
);


--
-- Name: local_artist; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.local_artist (
    id uuid NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    metadata_version integer DEFAULT 1 NOT NULL,
    metadata_revision bigint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    catalog_visible boolean DEFAULT true NOT NULL,
    CONSTRAINT local_artist_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT local_artist_metadata_revision_check CHECK ((metadata_revision >= 1)),
    CONSTRAINT local_artist_metadata_version_check CHECK ((metadata_version >= 1))
);


--
-- Name: local_matching_receipt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.local_matching_receipt (
    request_id uuid NOT NULL,
    group_id uuid NOT NULL,
    intent_hash text NOT NULL,
    preview_digest text NOT NULL,
    response jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT local_matching_receipt_intent_hash_check CHECK ((intent_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT local_matching_receipt_preview_digest_check CHECK ((preview_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT local_matching_receipt_response_check CHECK ((jsonb_typeof(response) = 'object'::text))
);


--
-- Name: local_recording; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.local_recording (
    id uuid NOT NULL,
    title text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    metadata_version integer DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    metadata_revision bigint DEFAULT 1 NOT NULL,
    CONSTRAINT local_recording_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT local_recording_metadata_revision_check CHECK ((metadata_revision >= 1)),
    CONSTRAINT local_recording_metadata_version_check CHECK ((metadata_version >= 1))
);


--
-- Name: local_release; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.local_release (
    id uuid NOT NULL,
    title text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    metadata_version integer DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    metadata_revision bigint DEFAULT 1 NOT NULL,
    primary_artist_id uuid,
    CONSTRAINT local_release_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT local_release_metadata_revision_check CHECK ((metadata_revision >= 1)),
    CONSTRAINT local_release_metadata_version_check CHECK ((metadata_version >= 1))
);


--
-- Name: local_track; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.local_track (
    id uuid NOT NULL,
    title text DEFAULT ''::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    metadata_version integer DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    metadata_revision bigint DEFAULT 1 NOT NULL,
    CONSTRAINT local_track_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT local_track_metadata_revision_check CHECK ((metadata_revision >= 1)),
    CONSTRAINT local_track_metadata_version_check CHECK ((metadata_version >= 1))
);


--
-- Name: manual_matching_admission; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.manual_matching_admission (
    request_id uuid NOT NULL,
    run_id uuid NOT NULL,
    group_id uuid NOT NULL,
    group_revision text NOT NULL,
    evaluation_revision text,
    selected_release_mbid uuid NOT NULL,
    lookup_operation_id uuid NOT NULL,
    cache_key text NOT NULL,
    canonical_input_digest bytea NOT NULL,
    plan_digest bytea NOT NULL,
    original_members jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT manual_matching_admission_cache_key_check CHECK ((length(btrim(cache_key)) > 0)),
    CONSTRAINT manual_matching_admission_canonical_input_digest_check CHECK ((octet_length(canonical_input_digest) = 32)),
    CONSTRAINT manual_matching_admission_evaluation_revision_check CHECK (((evaluation_revision IS NULL) OR (length(btrim(evaluation_revision)) > 0))),
    CONSTRAINT manual_matching_admission_group_revision_check CHECK ((length(btrim(group_revision)) > 0)),
    CONSTRAINT manual_matching_admission_original_members_check CHECK ((jsonb_typeof(original_members) = 'array'::text)),
    CONSTRAINT manual_matching_admission_plan_digest_check CHECK ((octet_length(plan_digest) = 32))
);


--
-- Name: manual_matching_lookup_seal; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.manual_matching_lookup_seal (
    request_id uuid NOT NULL,
    lookup_operation_id uuid NOT NULL,
    provider_source_id uuid NOT NULL,
    configuration_identity text NOT NULL,
    cache_key text NOT NULL,
    payload_sha256 bytea NOT NULL,
    cache_revision text,
    projection_sha256 bytea NOT NULL,
    sealed_at timestamp with time zone,
    canonical_dependencies jsonb,
    CONSTRAINT manual_matching_lookup_seal_cache_key_check CHECK ((length(btrim(cache_key)) > 0)),
    CONSTRAINT manual_matching_lookup_seal_canonical_dependencies_check CHECK (((canonical_dependencies IS NULL) OR (jsonb_typeof(canonical_dependencies) = 'object'::text))),
    CONSTRAINT manual_matching_lookup_seal_configuration_identity_check CHECK ((length(btrim(configuration_identity)) > 0)),
    CONSTRAINT manual_matching_lookup_seal_payload_sha256_check CHECK ((octet_length(payload_sha256) = 32)),
    CONSTRAINT manual_matching_lookup_seal_projection_sha256_check CHECK ((octet_length(projection_sha256) = 32))
);


--
-- Name: manual_matching_receipt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.manual_matching_receipt (
    request_id uuid NOT NULL,
    group_id uuid NOT NULL,
    local_release_id uuid,
    intent_hash text NOT NULL,
    preview_digest text NOT NULL,
    response jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    original_local_release_id uuid NOT NULL,
    retired_by_operation_id uuid,
    CONSTRAINT manual_matching_receipt_intent_hash_check CHECK ((intent_hash <> ''::text)),
    CONSTRAINT manual_matching_receipt_preview_digest_check CHECK ((preview_digest <> ''::text)),
    CONSTRAINT manual_matching_receipt_retirement_shape CHECK ((((local_release_id IS NOT NULL) AND (local_release_id = original_local_release_id) AND (retired_by_operation_id IS NULL)) OR ((local_release_id IS NULL) AND (retired_by_operation_id IS NOT NULL))))
);


--
-- Name: manual_picker_search; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.manual_picker_search (
    request_id uuid NOT NULL,
    group_id uuid NOT NULL,
    operation_id uuid NOT NULL,
    search_kind text NOT NULL,
    canonical_digest bytea NOT NULL,
    query_text text NOT NULL,
    page_offset integer NOT NULL,
    page_limit integer NOT NULL,
    provider_source_id uuid NOT NULL,
    configuration_identity text NOT NULL,
    cache_key text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT manual_picker_search_canonical_digest_check CHECK ((octet_length(canonical_digest) = 32)),
    CONSTRAINT manual_picker_search_page_limit_check CHECK ((page_limit > 0)),
    CONSTRAINT manual_picker_search_page_offset_check CHECK ((page_offset >= 0)),
    CONSTRAINT manual_picker_search_search_kind_check CHECK ((search_kind = ANY (ARRAY['artist_search'::text, 'release_search'::text, 'artist_release_browse'::text])))
);


--
-- Name: manual_picker_search_result; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.manual_picker_search_result (
    operation_id uuid NOT NULL,
    group_id uuid NOT NULL,
    search_kind text NOT NULL,
    provider_source_id uuid NOT NULL,
    configuration_identity text NOT NULL,
    cache_key text NOT NULL,
    payload jsonb NOT NULL,
    payload_sha256 bytea NOT NULL,
    cache_revision text,
    accepted_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT manual_picker_search_result_payload_check CHECK ((jsonb_typeof(payload) = 'object'::text)),
    CONSTRAINT manual_picker_search_result_payload_sha256_check CHECK ((octet_length(payload_sha256) = 32)),
    CONSTRAINT manual_picker_search_result_search_kind_check CHECK ((search_kind = ANY (ARRAY['artist_search'::text, 'release_search'::text, 'artist_release_browse'::text])))
);


--
-- Name: manual_track_revision; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.manual_track_revision (
    track_id uuid NOT NULL,
    revision bigint DEFAULT 1 NOT NULL
);


--
-- Name: matching_acquisition; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_acquisition (
    run_id uuid NOT NULL,
    intent_version integer NOT NULL,
    intent jsonb NOT NULL,
    intent_digest bytea NOT NULL,
    current_phase text NOT NULL,
    revision bigint DEFAULT 0 NOT NULL,
    CONSTRAINT matching_acquisition_current_phase_check CHECK ((length(btrim(current_phase)) > 0)),
    CONSTRAINT matching_acquisition_intent_check CHECK ((jsonb_typeof(intent) = 'object'::text)),
    CONSTRAINT matching_acquisition_intent_digest_check CHECK ((octet_length(intent_digest) = 32)),
    CONSTRAINT matching_acquisition_intent_version_check CHECK ((intent_version > 0)),
    CONSTRAINT matching_acquisition_revision_check CHECK ((revision >= 0))
);


--
-- Name: matching_acquisition_phase; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_acquisition_phase (
    run_id uuid NOT NULL,
    revision bigint NOT NULL,
    phase text NOT NULL,
    input jsonb NOT NULL,
    output jsonb NOT NULL,
    response_provenance jsonb NOT NULL,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT matching_acquisition_phase_input_check CHECK ((jsonb_typeof(input) = 'object'::text)),
    CONSTRAINT matching_acquisition_phase_output_check CHECK ((jsonb_typeof(output) = 'object'::text)),
    CONSTRAINT matching_acquisition_phase_phase_check CHECK ((length(btrim(phase)) > 0)),
    CONSTRAINT matching_acquisition_phase_response_provenance_check CHECK ((jsonb_typeof(response_provenance) = 'array'::text)),
    CONSTRAINT matching_acquisition_phase_revision_check CHECK ((revision >= 0))
);


--
-- Name: matching_apply_receipt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_apply_receipt (
    apply_operation_id uuid NOT NULL,
    group_id uuid NOT NULL,
    outcome text NOT NULL,
    applied_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT matching_apply_receipt_outcome_check CHECK ((outcome = ANY (ARRAY['applied'::text, 'review_required'::text, 'stale'::text])))
);


--
-- Name: matching_apply_request; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_apply_request (
    group_id uuid NOT NULL,
    parent_run_id uuid NOT NULL,
    evaluation_revision text NOT NULL,
    apply_operation_id uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    schema_version integer NOT NULL,
    CONSTRAINT matching_apply_request_evaluation_revision_check CHECK ((evaluation_revision <> ''::text)),
    CONSTRAINT matching_apply_request_schema_version CHECK ((schema_version = 3))
);


--
-- Name: matching_delivery; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_delivery (
    id bigint NOT NULL,
    run_id uuid NOT NULL,
    river_job_id bigint NOT NULL,
    registered_at timestamp with time zone DEFAULT now() NOT NULL,
    consumed_at timestamp with time zone,
    operation_attempt integer NOT NULL,
    claimed_execution_epoch bigint,
    claimed_attempted_at timestamp with time zone,
    CONSTRAINT matching_delivery_attempt_positive CHECK ((operation_attempt > 0)),
    CONSTRAINT matching_delivery_check CHECK (((claimed_attempted_at IS NULL) OR (claimed_execution_epoch IS NOT NULL))),
    CONSTRAINT matching_delivery_claimed_execution_epoch_check CHECK ((claimed_execution_epoch > 0))
);


--
-- Name: matching_delivery_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.matching_delivery_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: matching_delivery_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.matching_delivery_id_seq OWNED BY public.matching_delivery.id;


--
-- Name: matching_fallback_request_registration; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_fallback_request_registration (
    run_id uuid NOT NULL,
    stage_index integer NOT NULL,
    role text NOT NULL,
    request_id uuid NOT NULL,
    provider_source_id uuid CONSTRAINT matching_fallback_request_registrat_provider_source_id_not_null NOT NULL,
    configuration_identity text CONSTRAINT matching_fallback_request_regis_configuration_identity_not_null NOT NULL,
    kind text NOT NULL,
    cache_key text NOT NULL,
    canonical_input jsonb NOT NULL,
    input_sha256 bytea NOT NULL,
    registered_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT matching_fallback_request_registra_configuration_identity_check CHECK ((length(btrim(configuration_identity)) > 0)),
    CONSTRAINT matching_fallback_request_registration_cache_key_check CHECK ((length(btrim(cache_key)) > 0)),
    CONSTRAINT matching_fallback_request_registration_canonical_input_check CHECK ((jsonb_typeof(canonical_input) = 'object'::text)),
    CONSTRAINT matching_fallback_request_registration_input_sha256_check CHECK ((octet_length(input_sha256) = 32)),
    CONSTRAINT matching_fallback_request_registration_kind_check CHECK ((kind = ANY (ARRAY['provider_release_search'::text, 'provider_recording_search'::text]))),
    CONSTRAINT matching_fallback_request_registration_role_check CHECK ((role = 'search'::text)),
    CONSTRAINT matching_fallback_request_registration_stage_index_check CHECK ((stage_index >= 0))
);


--
-- Name: matching_fallback_search_receipt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_fallback_search_receipt (
    run_id uuid NOT NULL,
    request_id uuid NOT NULL,
    stage_index integer NOT NULL,
    provider_source_id uuid NOT NULL,
    configuration_identity text CONSTRAINT matching_fallback_search_receip_configuration_identity_not_null NOT NULL,
    cache_key text NOT NULL,
    request_input jsonb NOT NULL,
    payload jsonb NOT NULL,
    payload_sha256 bytea NOT NULL,
    cache_revision text,
    cache_generation bigint NOT NULL,
    fetch_order bigint NOT NULL,
    execution_epoch bigint NOT NULL,
    provider_attempt integer NOT NULL,
    river_job_id bigint NOT NULL,
    accepted_at timestamp with time zone DEFAULT now() NOT NULL,
    payload_digest_version smallint DEFAULT 2 CONSTRAINT matching_fallback_search_receip_payload_digest_version_not_null NOT NULL,
    CONSTRAINT matching_fallback_search_receipt_cache_generation_check CHECK ((cache_generation > 0)),
    CONSTRAINT matching_fallback_search_receipt_cache_key_check CHECK ((length(btrim(cache_key)) > 0)),
    CONSTRAINT matching_fallback_search_receipt_configuration_identity_check CHECK ((length(btrim(configuration_identity)) > 0)),
    CONSTRAINT matching_fallback_search_receipt_execution_epoch_check CHECK ((execution_epoch > 0)),
    CONSTRAINT matching_fallback_search_receipt_fetch_order_check CHECK ((fetch_order > 0)),
    CONSTRAINT matching_fallback_search_receipt_payload_check CHECK ((jsonb_typeof(payload) = 'object'::text)),
    CONSTRAINT matching_fallback_search_receipt_payload_digest_version_check CHECK ((payload_digest_version = 2)),
    CONSTRAINT matching_fallback_search_receipt_payload_sha256_check CHECK ((octet_length(payload_sha256) = 32)),
    CONSTRAINT matching_fallback_search_receipt_provider_attempt_check CHECK ((provider_attempt > 0)),
    CONSTRAINT matching_fallback_search_receipt_request_input_check CHECK ((jsonb_typeof(request_input) = 'object'::text)),
    CONSTRAINT matching_fallback_search_receipt_river_job_id_check CHECK ((river_job_id > 0)),
    CONSTRAINT matching_fallback_search_receipt_stage_index_check CHECK ((stage_index >= 0))
);


--
-- Name: matching_fallback_stage_fact; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_fallback_stage_fact (
    run_id uuid NOT NULL,
    stage_index integer NOT NULL,
    fact jsonb NOT NULL,
    CONSTRAINT matching_fallback_stage_fact_fact_check CHECK ((jsonb_typeof(fact) = 'object'::text)),
    CONSTRAINT matching_fallback_stage_fact_stage_index_check CHECK ((stage_index >= 0))
);


--
-- Name: matching_local_recheck; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_local_recheck (
    id uuid NOT NULL,
    local_apply_operation_id uuid NOT NULL,
    state text NOT NULL,
    next_recheck_at timestamp with time zone NOT NULL,
    incumbent_snapshot jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT matching_local_recheck_incumbent_snapshot_check CHECK ((((jsonb_typeof(incumbent_snapshot) = 'object'::text) IS TRUE) AND ((incumbent_snapshot ? 'version'::text) IS TRUE) AND ((jsonb_typeof((incumbent_snapshot -> 'version'::text)) = 'number'::text) IS TRUE) AND (((incumbent_snapshot ->> 'version'::text) = '1'::text) IS TRUE))),
    CONSTRAINT matching_local_recheck_state_check CHECK ((state = ANY (ARRAY['waiting'::text, 'publishing'::text])))
);


--
-- Name: matching_local_recheck_handoff; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_local_recheck_handoff (
    recheck_id uuid NOT NULL,
    id uuid NOT NULL,
    due_at timestamp with time zone NOT NULL,
    provider_source_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    endpoint text NOT NULL,
    configuration_identity text NOT NULL,
    threshold text NOT NULL,
    local_digest text NOT NULL,
    failure text NOT NULL,
    retrieval jsonb,
    CONSTRAINT matching_local_recheck_handoff_check CHECK (((failure = ''::text) = (retrieval IS NOT NULL))),
    CONSTRAINT matching_local_recheck_handoff_failure_check CHECK ((failure = ANY (ARRAY[''::text, 'outage'::text, 'incomplete'::text]))),
    CONSTRAINT matching_local_recheck_handoff_retrieval_check CHECK (((retrieval IS NULL) OR ((jsonb_typeof(retrieval) = 'object'::text) AND (octet_length((retrieval)::text) <= 2097152))))
);


--
-- Name: matching_local_recheck_publication; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_local_recheck_publication (
    operation_id uuid NOT NULL,
    recheck_id uuid NOT NULL,
    output_epoch uuid NOT NULL,
    position_id uuid NOT NULL,
    candidate_generation uuid CONSTRAINT matching_local_recheck_publicatio_candidate_generation_not_null NOT NULL,
    predecessor_position_id uuid CONSTRAINT matching_local_recheck_publica_predecessor_position_id_not_null NOT NULL,
    predecessor_generation uuid CONSTRAINT matching_local_recheck_publicat_predecessor_generation_not_null NOT NULL,
    predecessor_claim_id uuid CONSTRAINT matching_local_recheck_publicatio_predecessor_claim_id_not_null NOT NULL,
    same_path boolean NOT NULL,
    predecessor_snapshot jsonb CONSTRAINT matching_local_recheck_publicatio_predecessor_snapshot_not_null NOT NULL,
    committed_at timestamp with time zone,
    candidate_payload_sha256 text,
    CONSTRAINT matching_local_recheck_publication_candidate_payload_check CHECK (((candidate_payload_sha256 IS NULL) OR ((NOT same_path) AND (candidate_payload_sha256 ~ '^[0-9a-f]{64}$'::text)))),
    CONSTRAINT matching_local_recheck_publication_predecessor_snapshot_check CHECK ((((jsonb_typeof(predecessor_snapshot) = 'object'::text) AND ((predecessor_snapshot -> 'version'::text) = '1'::jsonb) AND ((predecessor_snapshot ->> 'position_id'::text) = (predecessor_position_id)::text) AND ((predecessor_snapshot ->> 'output_epoch'::text) = (output_epoch)::text) AND ((predecessor_snapshot ->> 'generation'::text) = (predecessor_generation)::text) AND ((predecessor_snapshot ->> 'namespace_claim_id'::text) = (predecessor_claim_id)::text) AND (jsonb_typeof((predecessor_snapshot -> 'relative_path'::text)) = 'string'::text) AND ((predecessor_snapshot ->> 'relative_path'::text) <> ''::text) AND (jsonb_typeof((predecessor_snapshot -> 'current'::text)) = 'object'::text) AND (((predecessor_snapshot -> 'current'::text) ->> 'generation'::text) = (predecessor_generation)::text) AND (((predecessor_snapshot -> 'current'::text) ->> 'relative_path'::text) = (predecessor_snapshot ->> 'relative_path'::text)) AND ((position_id <> predecessor_position_id) OR same_path)) IS TRUE))
);


--
-- Name: matching_local_recheck_source; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_local_recheck_source (
    recheck_id uuid NOT NULL,
    work_id uuid NOT NULL,
    source_location_id uuid NOT NULL,
    source_root_id uuid NOT NULL,
    media_variant_id uuid NOT NULL,
    unlink_target text NOT NULL,
    CONSTRAINT matching_local_recheck_source_unlink_target_check CHECK ((unlink_target <> ''::text))
);


--
-- Name: matching_provider_dependency; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_provider_dependency (
    parent_run_id uuid NOT NULL,
    request_id uuid NOT NULL,
    cache_key text NOT NULL,
    terminal_outcome text,
    settled_at timestamp with time zone,
    accepted_artist_response jsonb,
    parent_failure_at timestamp with time zone,
    current_calculation_recording_used boolean DEFAULT false CONSTRAINT matching_provider_dependenc_current_calculation_record_not_null NOT NULL,
    CONSTRAINT matching_artist_response_shape CHECK (((((accepted_artist_response IS NULL) OR (((jsonb_typeof(accepted_artist_response) = 'object'::text) AND (jsonb_typeof((accepted_artist_response -> 'payload'::text)) = 'object'::text) AND ((accepted_artist_response ->> 'kind'::text) = ANY (ARRAY['provider_artist_search'::text, 'provider_artist_lookup'::text, 'provider_artist_release_browse'::text, 'provider_release_lookup'::text])) AND ((accepted_artist_response ->> 'cache_key'::text) = cache_key) AND ((NOT (accepted_artist_response ? 'revision'::text)) OR (jsonb_typeof((accepted_artist_response -> 'revision'::text)) = 'string'::text)) AND
CASE
    WHEN ((accepted_artist_response ->> 'kind'::text) = 'provider_release_lookup'::text) THEN ((jsonb_typeof((accepted_artist_response -> 'projection'::text)) = 'object'::text) AND (jsonb_typeof(((accepted_artist_response -> 'projection'::text) -> 'Source'::text)) = 'object'::text) AND (jsonb_typeof(((accepted_artist_response -> 'projection'::text) -> 'Releases'::text)) = 'array'::text) AND (jsonb_typeof(((accepted_artist_response -> 'projection'::text) -> 'Responses'::text)) = 'object'::text))
    ELSE (NOT (accepted_artist_response ? 'projection'::text))
END) IS TRUE)) AND ((accepted_artist_response ->> 'role'::text) IS DISTINCT FROM 'canonical_header'::text)) OR (((jsonb_typeof(accepted_artist_response) = 'object'::text) AND
CASE
    WHEN (jsonb_typeof(accepted_artist_response) = 'object'::text) THEN ((accepted_artist_response - ARRAY['kind'::text, 'cache_key'::text, 'role'::text, 'payload'::text, 'revision'::text, 'projection'::text, 'canonical'::text]) = '{}'::jsonb)
    ELSE false
END AND ((accepted_artist_response ->> 'role'::text) = 'canonical_header'::text) AND ((accepted_artist_response ->> 'kind'::text) = 'provider_release_lookup'::text) AND ((accepted_artist_response ->> 'cache_key'::text) = cache_key) AND (cache_key ~ '^release-lookup:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text) AND (cache_key <> 'release-lookup:00000000-0000-0000-0000-000000000000'::text) AND (NOT (accepted_artist_response ? 'payload'::text)) AND (COALESCE((accepted_artist_response -> 'projection'::text), 'null'::jsonb) = 'null'::jsonb) AND (COALESCE((accepted_artist_response -> 'revision'::text), 'null'::jsonb) = 'null'::jsonb) AND (jsonb_typeof((accepted_artist_response -> 'canonical'::text)) = 'object'::text) AND
CASE
    WHEN (jsonb_typeof((accepted_artist_response -> 'canonical'::text)) = 'object'::text) THEN (((accepted_artist_response -> 'canonical'::text) - ARRAY['schema_version'::text, 'scope'::text, 'entities'::text, 'discographies'::text]) = '{}'::jsonb)
    ELSE false
END AND (jsonb_typeof(((accepted_artist_response -> 'canonical'::text) -> 'schema_version'::text)) = 'number'::text) AND (((accepted_artist_response -> 'canonical'::text) ->> 'schema_version'::text) = '1'::text) AND (jsonb_typeof(((accepted_artist_response -> 'canonical'::text) -> 'scope'::text)) = 'object'::text) AND
CASE
    WHEN (jsonb_typeof(((accepted_artist_response -> 'canonical'::text) -> 'scope'::text)) = 'object'::text) THEN ((((accepted_artist_response -> 'canonical'::text) -> 'scope'::text) - ARRAY['provider_source_id'::text, 'configuration_identity'::text]) = '{}'::jsonb)
    ELSE false
END AND (jsonb_typeof((((accepted_artist_response -> 'canonical'::text) -> 'scope'::text) -> 'provider_source_id'::text)) = 'string'::text) AND ((((accepted_artist_response -> 'canonical'::text) -> 'scope'::text) ->> 'provider_source_id'::text) ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text) AND ((((accepted_artist_response -> 'canonical'::text) -> 'scope'::text) ->> 'provider_source_id'::text) <> '00000000-0000-0000-0000-000000000000'::text) AND (jsonb_typeof((((accepted_artist_response -> 'canonical'::text) -> 'scope'::text) -> 'configuration_identity'::text)) = 'string'::text) AND ((((accepted_artist_response -> 'canonical'::text) -> 'scope'::text) ->> 'configuration_identity'::text) <> ''::text) AND
CASE
    WHEN (jsonb_typeof(((accepted_artist_response -> 'canonical'::text) -> 'entities'::text)) = 'array'::text) THEN (jsonb_array_length(((accepted_artist_response -> 'canonical'::text) -> 'entities'::text)) = 1)
    ELSE false
END AND (((accepted_artist_response -> 'canonical'::text) -> 'discographies'::text) = '[]'::jsonb) AND (jsonb_typeof((((accepted_artist_response -> 'canonical'::text) -> 'entities'::text) -> 0)) = 'object'::text) AND
CASE
    WHEN (jsonb_typeof((((accepted_artist_response -> 'canonical'::text) -> 'entities'::text) -> 0)) = 'object'::text) THEN (((((accepted_artist_response -> 'canonical'::text) -> 'entities'::text) -> 0) - ARRAY['kind'::text, 'mbid'::text, 'content_revision'::text, 'absent'::text]) = '{}'::jsonb)
    ELSE false
END AND (((((accepted_artist_response -> 'canonical'::text) -> 'entities'::text) -> 0) ->> 'kind'::text) = 'release'::text) AND (((((accepted_artist_response -> 'canonical'::text) -> 'entities'::text) -> 0) ->> 'mbid'::text) = SUBSTRING(cache_key FROM 16)) AND (COALESCE(((((accepted_artist_response -> 'canonical'::text) -> 'entities'::text) -> 0) -> 'absent'::text), 'false'::jsonb) = 'false'::jsonb) AND
CASE
    WHEN ((jsonb_typeof(((((accepted_artist_response -> 'canonical'::text) -> 'entities'::text) -> 0) -> 'content_revision'::text)) = 'number'::text) AND (((((accepted_artist_response -> 'canonical'::text) -> 'entities'::text) -> 0) ->> 'content_revision'::text) ~ '^[1-9][0-9]{0,18}$'::text)) THEN ((((((accepted_artist_response -> 'canonical'::text) -> 'entities'::text) -> 0) ->> 'content_revision'::text))::numeric <= ('9223372036854775807'::bigint)::numeric)
    ELSE false
END) IS TRUE))),
    CONSTRAINT matching_provider_dependency_cache_key_check CHECK ((length(btrim(cache_key)) > 0)),
    CONSTRAINT matching_provider_dependency_check CHECK (((terminal_outcome IS NULL) = (settled_at IS NULL))),
    CONSTRAINT matching_provider_dependency_parent_failure_check CHECK (((parent_failure_at IS NULL) OR ((NOT (terminal_outcome IS DISTINCT FROM 'failed'::text)) AND (settled_at IS NOT NULL) AND (settled_at <= parent_failure_at)))),
    CONSTRAINT matching_provider_dependency_recording_use_check CHECK (((NOT current_calculation_recording_used) OR (cache_key ~~ 'recording-lookup:%'::text))),
    CONSTRAINT matching_provider_dependency_terminal_outcome_check CHECK (((terminal_outcome IS NULL) OR (terminal_outcome = ANY (ARRAY['succeeded'::text, 'failed'::text]))))
);


--
-- Name: matching_run; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_run (
    id uuid NOT NULL,
    operation_id uuid NOT NULL,
    plan_admission_key text NOT NULL,
    plan_digest bytea NOT NULL,
    immutable_plan jsonb NOT NULL,
    grouping_revision bigint NOT NULL,
    grouping_epoch bigint NOT NULL,
    provider_source_id uuid NOT NULL,
    provider_configuration_identity text NOT NULL,
    policy_version text NOT NULL,
    state text NOT NULL,
    execution_epoch bigint DEFAULT 0 NOT NULL,
    current_river_job_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    active_river_job_id bigint,
    active_river_attempt integer,
    active_execution_epoch bigint,
    fence_version integer DEFAULT 1 NOT NULL,
    quiesced_at timestamp with time zone,
    provider_wake_generation bigint DEFAULT 0 NOT NULL,
    CONSTRAINT matching_run_active_claim_complete CHECK ((((active_river_job_id IS NULL) AND (active_river_attempt IS NULL) AND (active_execution_epoch IS NULL)) OR ((active_river_job_id IS NOT NULL) AND (active_river_attempt IS NOT NULL) AND (active_execution_epoch IS NOT NULL)))),
    CONSTRAINT matching_run_execution_epoch_check CHECK ((execution_epoch >= 0)),
    CONSTRAINT matching_run_fence_version_check CHECK ((fence_version = ANY (ARRAY[1, 2]))),
    CONSTRAINT matching_run_grouping_epoch_check CHECK ((grouping_epoch >= 0)),
    CONSTRAINT matching_run_grouping_revision_check CHECK ((grouping_revision >= 0)),
    CONSTRAINT matching_run_immutable_plan_check CHECK ((jsonb_typeof(immutable_plan) = 'object'::text)),
    CONSTRAINT matching_run_plan_admission_key_check CHECK ((length(btrim(plan_admission_key)) > 0)),
    CONSTRAINT matching_run_plan_digest_check CHECK ((octet_length(plan_digest) = 32)),
    CONSTRAINT matching_run_policy_version_check CHECK ((length(btrim(policy_version)) > 0)),
    CONSTRAINT matching_run_provider_configuration_identity_check CHECK ((length(btrim(provider_configuration_identity)) > 0)),
    CONSTRAINT matching_run_provider_wake_generation_check CHECK ((provider_wake_generation >= 0)),
    CONSTRAINT matching_run_quiescence_has_no_active_owner CHECK (((quiesced_at IS NULL) OR ((active_river_job_id IS NULL) AND (active_river_attempt IS NULL) AND (active_execution_epoch IS NULL)))),
    CONSTRAINT matching_run_state_check CHECK ((state = ANY (ARRAY['queued'::text, 'running'::text, 'waiting_provider'::text, 'waiting_policy'::text, 'succeeded'::text, 'failed'::text])))
);


--
-- Name: matching_run_retirement_authorization; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_run_retirement_authorization (
    run_id uuid NOT NULL,
    transaction_id xid8 DEFAULT pg_current_xact_id() NOT NULL,
    authorized_at timestamp with time zone DEFAULT transaction_timestamp() NOT NULL,
    cleanup_cutoff timestamp with time zone DEFAULT (transaction_timestamp() - '24:00:00'::interval) NOT NULL,
    authorization_kind text DEFAULT 'automatic_fallback'::text CONSTRAINT matching_run_retirement_authorizati_authorization_kind_not_null NOT NULL,
    CONSTRAINT matching_run_retirement_authorization_authorization_kind_check CHECK ((authorization_kind = ANY (ARRAY['automatic_fallback'::text, 'obsolete_quiesced'::text]))),
    CONSTRAINT matching_run_retirement_authorization_obsolete_v2 CHECK (((authorization_kind <> 'obsolete_quiesced'::text) OR (cleanup_cutoff <= (authorized_at - '24:00:00'::interval))))
);


--
-- Name: matching_run_target; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.matching_run_target (
    run_id uuid NOT NULL,
    group_id uuid NOT NULL,
    captured_group_revision text NOT NULL,
    target_generation bigint NOT NULL,
    authority_revision bigint DEFAULT 0 NOT NULL,
    target_capture jsonb,
    target_capture_digest bytea,
    reconciliation_generation bigint,
    CONSTRAINT matching_run_target_authority_revision_check CHECK ((authority_revision >= 0)),
    CONSTRAINT matching_run_target_capture_digest_length CHECK (((target_capture_digest IS NULL) OR (octet_length(target_capture_digest) = 32))),
    CONSTRAINT matching_run_target_capture_pair CHECK (((target_capture IS NULL) = (target_capture_digest IS NULL))),
    CONSTRAINT matching_run_target_captured_group_revision_check CHECK ((length(btrim(captured_group_revision)) > 0)),
    CONSTRAINT matching_run_target_reconciliation_generation_check CHECK (((reconciliation_generation IS NULL) OR (reconciliation_generation > 0))),
    CONSTRAINT matching_run_target_target_generation_check CHECK ((target_generation > 0))
);


--
-- Name: media_fingerprint_result; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.media_fingerprint_result (
    id uuid NOT NULL,
    fpcalc_version text NOT NULL,
    version_banner text NOT NULL,
    algorithm_namespace text NOT NULL,
    algorithm_id smallint NOT NULL,
    fingerprint text NOT NULL,
    reported_duration double precision NOT NULL,
    calculated_at timestamp with time zone NOT NULL,
    applied_operation_id uuid NOT NULL,
    parser_contract_version integer NOT NULL,
    source_sha256 bytea,
    winning_result_id uuid NOT NULL,
    CONSTRAINT media_fingerprint_result_algorithm_id_check CHECK (((algorithm_id >= 0) AND (algorithm_id <= 255))),
    CONSTRAINT media_fingerprint_result_algorithm_namespace_check CHECK ((algorithm_namespace <> ''::text)),
    CONSTRAINT media_fingerprint_result_fingerprint_check CHECK ((fingerprint <> ''::text)),
    CONSTRAINT media_fingerprint_result_fpcalc_version_check CHECK ((fpcalc_version <> ''::text)),
    CONSTRAINT media_fingerprint_result_parser_contract_version_check CHECK ((parser_contract_version > 0)),
    CONSTRAINT media_fingerprint_result_reported_duration_check CHECK (((reported_duration >= (0)::double precision) AND (reported_duration < 'Infinity'::double precision))),
    CONSTRAINT media_fingerprint_result_source_sha256_length CHECK (((source_sha256 IS NULL) OR (octet_length(source_sha256) = 32))),
    CONSTRAINT media_fingerprint_result_version_banner_check CHECK ((version_banner <> ''::text))
);


--
-- Name: media_metadata_result; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.media_metadata_result (
    id uuid NOT NULL,
    source_sha256 bytea,
    observed_tags jsonb NOT NULL,
    provenance jsonb NOT NULL,
    observed_at timestamp with time zone NOT NULL,
    winning_result_id uuid NOT NULL,
    applied_operation_id uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    cover_observed boolean DEFAULT false NOT NULL,
    cover_data bytea,
    cover_mime text,
    cover_sha256 bytea,
    cover_size_bytes bigint,
    properties jsonb,
    cover_error text,
    tag_encoding jsonb,
    CONSTRAINT media_metadata_result_cover_error_check CHECK (((cover_error IS NULL) OR ((length(cover_error) > 0) AND (cover_observed IS TRUE) AND (cover_data IS NULL)))),
    CONSTRAINT media_metadata_result_cover_facts_check CHECK ((((cover_data IS NULL) AND (cover_mime IS NULL) AND (cover_sha256 IS NULL) AND (cover_size_bytes IS NULL)) OR ((cover_data IS NOT NULL) AND (cover_mime IS NOT NULL) AND (cover_sha256 IS NOT NULL) AND (cover_size_bytes IS NOT NULL) AND (cover_observed IS TRUE) AND (cover_mime ~~ 'image/%'::text) AND (octet_length(cover_sha256) = 32) AND (cover_size_bytes = octet_length(cover_data))))),
    CONSTRAINT media_metadata_result_observed_tags_check CHECK ((jsonb_typeof(observed_tags) = 'object'::text)),
    CONSTRAINT media_metadata_result_provenance_check CHECK ((jsonb_typeof(provenance) = 'object'::text)),
    CONSTRAINT media_metadata_result_sha256_length CHECK (((source_sha256 IS NULL) OR (octet_length(source_sha256) = 32))),
    CONSTRAINT media_metadata_result_tag_encoding_check CHECK (((tag_encoding IS NULL) OR ((jsonb_typeof(tag_encoding) = 'object'::text) IS TRUE)))
);


--
-- Name: media_probe_cache; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.media_probe_cache (
    source_sha256 bytea NOT NULL,
    ffprobe_version text NOT NULL,
    ffprobe_version_sha256 bytea NOT NULL,
    analysis_policy_version integer NOT NULL,
    result_id uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT media_probe_cache_analysis_policy_version_check CHECK ((analysis_policy_version >= 1)),
    CONSTRAINT media_probe_cache_ffprobe_version_check CHECK ((ffprobe_version <> ''::text))
);


--
-- Name: media_variant; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.media_variant (
    id uuid NOT NULL,
    size_bytes bigint NOT NULL,
    analysis_policy_version integer,
    ffprobe_version text,
    ffprobe_json jsonb,
    observed_tags jsonb,
    inspected_at timestamp with time zone,
    applied_operation_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    source_sha256 bytea,
    sha256_calculated_at timestamp with time zone,
    sha256_algorithm text,
    sha256_applied_operation_id uuid,
    audio_stream_count integer,
    CONSTRAINT media_variant_analysis_policy_version_positive CHECK ((analysis_policy_version >= 1)),
    CONSTRAINT media_variant_audio_stream_count_nonnegative CHECK (((audio_stream_count IS NULL) OR (audio_stream_count >= 0))),
    CONSTRAINT media_variant_ffprobe_version_not_empty CHECK ((ffprobe_version <> ''::text)),
    CONSTRAINT media_variant_probe_group_all_or_none CHECK ((((ffprobe_version IS NULL) AND (ffprobe_json IS NULL) AND (analysis_policy_version IS NULL) AND (observed_tags IS NULL) AND (inspected_at IS NULL) AND (applied_operation_id IS NULL)) OR ((ffprobe_version IS NOT NULL) AND (ffprobe_json IS NOT NULL) AND (analysis_policy_version IS NOT NULL) AND (observed_tags IS NOT NULL) AND (inspected_at IS NOT NULL) AND (applied_operation_id IS NOT NULL)))),
    CONSTRAINT media_variant_probe_values_valid CHECK (((ffprobe_version IS NULL) OR ((ffprobe_version <> ''::text) AND (analysis_policy_version >= 1) AND (jsonb_typeof(observed_tags) = 'object'::text)))),
    CONSTRAINT media_variant_sha256_length CHECK (((source_sha256 IS NULL) OR (octet_length(source_sha256) = 32))),
    CONSTRAINT media_variant_sha256_provenance CHECK ((((source_sha256 IS NULL) AND (sha256_calculated_at IS NULL) AND (sha256_algorithm IS NULL) AND (sha256_applied_operation_id IS NULL)) OR ((source_sha256 IS NOT NULL) AND (sha256_calculated_at IS NOT NULL) AND (sha256_algorithm IS NOT NULL) AND (sha256_algorithm <> ''::text) AND (sha256_applied_operation_id IS NOT NULL)))),
    CONSTRAINT media_variant_size_not_negative CHECK ((size_bytes >= 0))
);


--
-- Name: musicbrainz_accepted_alias; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.musicbrainz_accepted_alias (
    provider_id uuid NOT NULL,
    entity_kind text NOT NULL,
    old_mbid uuid NOT NULL,
    target_mbid uuid NOT NULL,
    issue_target_mbid uuid NOT NULL,
    provider_source_id uuid NOT NULL,
    configuration_identity text NOT NULL,
    issue_fetch_order bigint NOT NULL,
    old_provider_key text GENERATED ALWAYS AS ((old_mbid)::text) STORED NOT NULL,
    target_provider_key text GENERATED ALWAYS AS ((target_mbid)::text) STORED NOT NULL,
    old_bindable boolean GENERATED ALWAYS AS (false) STORED NOT NULL,
    target_bindable boolean GENERATED ALWAYS AS (true) STORED NOT NULL,
    CONSTRAINT musicbrainz_accepted_alias_check CHECK ((old_mbid <> target_mbid)),
    CONSTRAINT musicbrainz_accepted_alias_configuration_identity_check CHECK ((configuration_identity <> ''::text)),
    CONSTRAINT musicbrainz_accepted_alias_entity_kind_check CHECK ((entity_kind = ANY (ARRAY['artist'::text, 'release'::text, 'recording'::text]))),
    CONSTRAINT musicbrainz_accepted_alias_issue_fetch_order_check CHECK ((issue_fetch_order > 0))
);


--
-- Name: musicbrainz_binding_eligibility; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.musicbrainz_binding_eligibility (
    provider_id uuid NOT NULL,
    entity_kind text NOT NULL,
    provider_key text NOT NULL,
    bindable boolean DEFAULT true NOT NULL,
    retired_mbid uuid GENERATED ALWAYS AS (
CASE
    WHEN (NOT bindable) THEN (provider_key)::uuid
    ELSE NULL::uuid
END) STORED,
    CONSTRAINT musicbrainz_binding_eligibility_check CHECK ((bindable OR (provider_key = (retired_mbid)::text))),
    CONSTRAINT musicbrainz_binding_eligibility_entity_kind_check CHECK ((entity_kind = ANY (ARRAY['artist'::text, 'release'::text, 'recording'::text])))
);


--
-- Name: musicbrainz_evidence_revision; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.musicbrainz_evidence_revision (
    provider_source_id uuid NOT NULL,
    entity_kind text NOT NULL,
    provider_key text NOT NULL,
    revision bigint NOT NULL,
    last_writer xid8 NOT NULL,
    base_revision bigint NOT NULL,
    CONSTRAINT musicbrainz_evidence_revision_base_revision_check CHECK ((base_revision >= 0)),
    CONSTRAINT musicbrainz_evidence_revision_entity_kind_check CHECK ((entity_kind = ANY (ARRAY['artist'::text, 'release'::text, 'recording'::text]))),
    CONSTRAINT musicbrainz_evidence_revision_revision_check CHECK ((revision > 0))
);


--
-- Name: musicbrainz_graph_revision; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.musicbrainz_graph_revision (
    provider_id uuid NOT NULL,
    entity_kind text NOT NULL,
    provider_key text NOT NULL,
    revision bigint NOT NULL,
    last_writer xid8 NOT NULL,
    base_revision bigint NOT NULL,
    CONSTRAINT musicbrainz_graph_revision_base_revision_check CHECK ((base_revision >= 0)),
    CONSTRAINT musicbrainz_graph_revision_entity_kind_check CHECK ((entity_kind = ANY (ARRAY['artist'::text, 'release'::text, 'recording'::text]))),
    CONSTRAINT musicbrainz_graph_revision_revision_check CHECK ((revision > 0))
);


--
-- Name: musicbrainz_lookup_issue; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.musicbrainz_lookup_issue (
    provider_source_id uuid NOT NULL,
    configuration_identity text NOT NULL,
    entity_kind text NOT NULL,
    mbid uuid NOT NULL,
    status text NOT NULL,
    replacement_mbid uuid,
    merge_conflict_reason text,
    merge_conflict_fetch_order bigint,
    observed_at timestamp with time zone NOT NULL,
    generation bigint NOT NULL,
    fetch_order bigint NOT NULL,
    CONSTRAINT musicbrainz_lookup_issue_check CHECK ((((status = 'not_found'::text) AND (replacement_mbid IS NULL)) OR ((status = 'replacement_pending'::text) AND (replacement_mbid IS NOT NULL) AND (replacement_mbid <> mbid)))),
    CONSTRAINT musicbrainz_lookup_issue_configuration_identity_check CHECK ((configuration_identity <> ''::text)),
    CONSTRAINT musicbrainz_lookup_issue_entity_kind_check CHECK ((entity_kind = ANY (ARRAY['artist'::text, 'release'::text, 'recording'::text]))),
    CONSTRAINT musicbrainz_lookup_issue_fetch_order_check CHECK ((fetch_order > 0)),
    CONSTRAINT musicbrainz_lookup_issue_generation_check CHECK ((generation > 0)),
    CONSTRAINT musicbrainz_lookup_issue_merge_conflict_reason_check CHECK (((merge_conflict_reason IS NULL) OR (merge_conflict_reason <> ''::text))),
    CONSTRAINT musicbrainz_lookup_issue_status_check CHECK ((status = ANY (ARRAY['not_found'::text, 'replacement_pending'::text])))
);


--
-- Name: musicbrainz_manual_entity_receipt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.musicbrainz_manual_entity_receipt (
    preview_digest text NOT NULL,
    provider_id uuid NOT NULL,
    entity_kind text NOT NULL,
    old_provider_entity_id uuid CONSTRAINT musicbrainz_manual_entity_recei_old_provider_entity_id_not_null NOT NULL,
    intent jsonb NOT NULL,
    confirmed_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT musicbrainz_manual_entity_receipt_entity_kind_check CHECK ((entity_kind = ANY (ARRAY['artist'::text, 'recording'::text]))),
    CONSTRAINT musicbrainz_manual_entity_receipt_intent_check CHECK ((jsonb_typeof(intent) = 'object'::text)),
    CONSTRAINT musicbrainz_manual_entity_receipt_preview_digest_check CHECK ((preview_digest ~ '^[0-9a-f]{64}$'::text))
);


--
-- Name: musicbrainz_manual_release_receipt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.musicbrainz_manual_release_receipt (
    request_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    source_id uuid NOT NULL,
    configuration_identity text CONSTRAINT musicbrainz_manual_release_rece_configuration_identity_not_null NOT NULL,
    local_release_id uuid NOT NULL,
    retired_mbid uuid NOT NULL,
    target_mbid uuid NOT NULL,
    preview_digest text NOT NULL,
    intent jsonb NOT NULL,
    confirmed_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT musicbrainz_manual_release_receipt_check CHECK ((retired_mbid <> target_mbid)),
    CONSTRAINT musicbrainz_manual_release_receipt_configuration_identity_check CHECK ((configuration_identity <> ''::text)),
    CONSTRAINT musicbrainz_manual_release_receipt_intent_check CHECK ((jsonb_typeof(intent) = 'object'::text)),
    CONSTRAINT musicbrainz_manual_release_receipt_preview_digest_check CHECK ((preview_digest ~ '^[0-9a-f]{64}$'::text))
);


--
-- Name: obsolete_publication_output_cleanup; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.obsolete_publication_output_cleanup (
    operation_id uuid NOT NULL,
    epoch uuid NOT NULL,
    position_id uuid NOT NULL,
    generation uuid NOT NULL,
    relative_path text NOT NULL,
    native_path text NOT NULL,
    namespace_claim_id uuid NOT NULL,
    claim_node_kind text GENERATED ALWAYS AS ('file'::text) STORED NOT NULL,
    file_size bigint NOT NULL,
    modified_at timestamp with time zone NOT NULL,
    state text NOT NULL,
    safe_error text,
    CONSTRAINT obsolete_publication_output_cleanup_error_check CHECK ((((state = 'failed'::text) AND (safe_error IS NOT NULL) AND (safe_error <> ''::text)) OR ((state <> 'failed'::text) AND (safe_error IS NULL)))),
    CONSTRAINT obsolete_publication_output_cleanup_ids_check CHECK (((operation_id <> '00000000-0000-0000-0000-000000000000'::uuid) AND (epoch <> '00000000-0000-0000-0000-000000000000'::uuid) AND (position_id <> '00000000-0000-0000-0000-000000000000'::uuid) AND (generation <> '00000000-0000-0000-0000-000000000000'::uuid) AND (namespace_claim_id <> '00000000-0000-0000-0000-000000000000'::uuid))),
    CONSTRAINT obsolete_publication_output_cleanup_native_path_check CHECK ((((native_path ~ '^/'::text) OR (native_path ~ '^[A-Za-z]:[/\\\\]'::text)) IS TRUE)),
    CONSTRAINT obsolete_publication_output_cleanup_path_check CHECK (((relative_path <> ''::text) AND (relative_path !~ '(^/|\\|:|(^|/)\.\.?(/|$))'::text) AND (native_path <> ''::text))),
    CONSTRAINT obsolete_publication_output_cleanup_size_check CHECK ((file_size >= 0)),
    CONSTRAINT obsolete_publication_output_cleanup_state_check CHECK ((state = ANY (ARRAY['queued'::text, 'running'::text, 'failed'::text])))
);


--
-- Name: operation; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.operation (
    id uuid NOT NULL,
    kind text NOT NULL,
    state text NOT NULL,
    stage text NOT NULL,
    input_snapshot jsonb NOT NULL,
    bytes_completed bigint DEFAULT 0 NOT NULL,
    bytes_total bigint,
    safe_error text,
    river_job_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    target_installation_id uuid,
    attempt integer DEFAULT 1 NOT NULL,
    target_source_root_id uuid,
    target_source_location_id uuid,
    source_analysis_mode text,
    target_work_id uuid,
    target_step text,
    tools_read_required boolean DEFAULT false NOT NULL,
    rerun_target boolean DEFAULT false NOT NULL,
    provider_source_id uuid,
    provider_configuration_identity text,
    provider_cache_key text,
    provider_explicit_refresh boolean DEFAULT false NOT NULL,
    provider_delivery_claimed_at timestamp with time zone,
    provider_execution_epoch integer DEFAULT 0 NOT NULL,
    mandatory_artist_search boolean DEFAULT false NOT NULL,
    mandatory_artist_search_attempts integer DEFAULT 0 NOT NULL,
    mandatory_artist_search_retry_at timestamp with time zone,
    mandatory_artist_search_last_charged_epoch bigint,
    provider_result_epoch bigint,
    provider_result_order bigint,
    provider_result_generation bigint,
    provider_result_digest bytea,
    provider_result_kind text,
    provider_result_revision bigint DEFAULT 0 NOT NULL,
    delivery_diagnostic_revision bigint DEFAULT 0 NOT NULL,
    CONSTRAINT operation_analysis_target_shape CHECK (((kind <> 'analyze_source'::text) OR ((target_installation_id IS NULL) AND ((state <> ALL (ARRAY['queued'::text, 'running'::text])) OR (target_source_root_id IS NOT NULL))))),
    CONSTRAINT operation_attempt_check CHECK ((attempt > 0)),
    CONSTRAINT operation_bytes_completed_check CHECK ((bytes_completed >= 0)),
    CONSTRAINT operation_check CHECK (((bytes_total IS NULL) OR (bytes_total >= bytes_completed))),
    CONSTRAINT operation_delivery_diagnostic_revision_check CHECK ((delivery_diagnostic_revision >= 0)),
    CONSTRAINT operation_failed_has_error CHECK (((state <> 'failed'::text) OR (safe_error IS NOT NULL))),
    CONSTRAINT operation_finished_at_matches_state CHECK ((((state = ANY (ARRAY['queued'::text, 'running'::text])) AND (finished_at IS NULL)) OR ((state = ANY (ARRAY['failed'::text, 'succeeded'::text])) AND (finished_at IS NOT NULL)))),
    CONSTRAINT operation_kind_check CHECK ((kind = ANY (ARRAY['install'::text, 'activate'::text, 'delete'::text, 'delete_library_v1'::text, 'move_tools_root'::text, 'scan_source'::text, 'analyze_source'::text, 'cleanup_source_analysis_artifacts'::text, 'provider_release_lookup'::text, 'provider_recording_lookup'::text, 'provider_release_search'::text, 'provider_recording_search'::text, 'provider_artist_search'::text, 'provider_artist_lookup'::text, 'provider_artist_release_browse'::text, 'provider_acoustid_lookup'::text, 'matching_evaluation_v1'::text, 'matching_apply_v1'::text, 'publish_track_v1'::text, 'cleanup_publication_sources_v1'::text, 'retry_publication_sources_v1'::text, 'obsolete_publication_output_cleanup_v1'::text, 'refresh_genre_catalog_v1'::text, 'prepare_publication_lyrics_v1'::text]))),
    CONSTRAINT operation_library_deletion_residual_subset CHECK (((kind <> 'delete_library_v1'::text) OR (public.valid_library_deletion_residual(input_snapshot, state) IS TRUE))),
    CONSTRAINT operation_library_deletion_shape CHECK (((kind <> 'delete_library_v1'::text) OR (((target_installation_id IS NULL) AND (target_source_root_id IS NULL) AND (target_source_location_id IS NULL) AND (source_analysis_mode IS NULL) AND (target_work_id IS NULL) AND (target_step IS NULL) AND (provider_source_id IS NULL) AND (provider_configuration_identity IS NULL) AND (provider_cache_key IS NULL) AND (provider_explicit_refresh IS FALSE) AND (jsonb_typeof(input_snapshot) = 'object'::text) AND (input_snapshot ?& ARRAY['schema_version'::text, 'scope'::text, 'scope_digest'::text, 'confirmation_digest'::text, 'ownership_witnesses'::text, 'residual_publication_ids'::text, 'dependencies'::text]) AND ((input_snapshot - ARRAY['schema_version'::text, 'scope'::text, 'scope_digest'::text, 'confirmation_digest'::text, 'ownership_witnesses'::text, 'residual_publication_ids'::text, 'dependencies'::text]) = '{}'::jsonb) AND ((input_snapshot ->> 'schema_version'::text) = '2'::text) AND (jsonb_typeof((input_snapshot -> 'scope'::text)) = 'object'::text) AND (jsonb_typeof((input_snapshot -> 'dependencies'::text)) = 'object'::text) AND (jsonb_typeof((input_snapshot -> 'ownership_witnesses'::text)) = 'array'::text) AND (jsonb_typeof((input_snapshot -> 'residual_publication_ids'::text)) = 'array'::text) AND (length((input_snapshot ->> 'scope_digest'::text)) = 64) AND ((input_snapshot ->> 'scope_digest'::text) ~ '^[0-9a-f]{64}$'::text) AND (length((input_snapshot ->> 'confirmation_digest'::text)) = 64) AND ((input_snapshot ->> 'confirmation_digest'::text) ~ '^[0-9a-f]{64}$'::text)) IS TRUE))),
    CONSTRAINT operation_library_deletion_target_shape CHECK (((kind <> 'delete_library_v1'::text) OR (((jsonb_typeof((input_snapshot -> 'scope'::text)) = 'object'::text) AND (jsonb_typeof(((input_snapshot -> 'scope'::text) -> 'publication_ids'::text)) = 'array'::text) AND (jsonb_typeof(((input_snapshot -> 'scope'::text) -> 'manual_receipt_request_ids'::text)) = 'array'::text) AND (public.valid_library_deletion_uuid_array(((input_snapshot -> 'scope'::text) -> 'publication_ids'::text)) IS TRUE) AND (public.valid_library_deletion_uuid_array(((input_snapshot -> 'scope'::text) -> 'manual_receipt_request_ids'::text)) IS TRUE) AND (length(((input_snapshot -> 'scope'::text) ->> 'dependency_digest'::text)) = 64) AND (((input_snapshot -> 'scope'::text) ->> 'dependency_digest'::text) ~ '^[0-9a-f]{64}$'::text) AND (((((input_snapshot -> 'scope'::text) ->> 'kind'::text) = ANY (ARRAY['publication'::text, 'release'::text])) AND ((input_snapshot -> 'scope'::text) ?& ARRAY['release_id'::text, 'kind'::text, 'publication_ids'::text, 'manual_receipt_request_ids'::text, 'dependency_digest'::text]) AND (((input_snapshot -> 'scope'::text) - ARRAY['release_id'::text, 'kind'::text, 'publication_ids'::text, 'manual_receipt_request_ids'::text, 'dependency_digest'::text]) = '{}'::jsonb) AND (((input_snapshot -> 'scope'::text) ->> 'release_id'::text) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text) AND ((((input_snapshot -> 'scope'::text) ->> 'kind'::text) = 'release'::text) OR ((jsonb_array_length(((input_snapshot -> 'scope'::text) -> 'publication_ids'::text)) = 1) AND (jsonb_array_length(((input_snapshot -> 'scope'::text) -> 'manual_receipt_request_ids'::text)) = 0)))) OR ((((input_snapshot -> 'scope'::text) ->> 'kind'::text) = 'artist'::text) AND ((input_snapshot -> 'scope'::text) ?& ARRAY['artist_id'::text, 'artist_release_ids'::text, 'artist_reference_release_ids'::text, 'warning_release_ids'::text, 'kind'::text, 'publication_ids'::text, 'manual_receipt_request_ids'::text, 'dependency_digest'::text]) AND (((input_snapshot -> 'scope'::text) - ARRAY['artist_id'::text, 'artist_release_ids'::text, 'artist_reference_release_ids'::text, 'warning_release_ids'::text, 'kind'::text, 'publication_ids'::text, 'manual_receipt_request_ids'::text, 'dependency_digest'::text]) = '{}'::jsonb) AND (((input_snapshot -> 'scope'::text) ->> 'artist_id'::text) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text) AND (jsonb_typeof(((input_snapshot -> 'scope'::text) -> 'artist_release_ids'::text)) = 'array'::text) AND (jsonb_typeof(((input_snapshot -> 'scope'::text) -> 'artist_reference_release_ids'::text)) = 'array'::text) AND (jsonb_typeof(((input_snapshot -> 'scope'::text) -> 'warning_release_ids'::text)) = 'array'::text) AND (public.valid_library_deletion_uuid_array(((input_snapshot -> 'scope'::text) -> 'artist_release_ids'::text)) IS TRUE) AND (public.valid_library_deletion_uuid_array(((input_snapshot -> 'scope'::text) -> 'artist_reference_release_ids'::text)) IS TRUE) AND (public.valid_library_deletion_uuid_array(((input_snapshot -> 'scope'::text) -> 'warning_release_ids'::text)) IS TRUE)))) IS TRUE))),
    CONSTRAINT operation_mandatory_artist_search_budget_check CHECK (((((mandatory_artist_search_attempts = 0) AND (mandatory_artist_search_last_charged_epoch IS NULL)) OR (((mandatory_artist_search_attempts >= 1) AND (mandatory_artist_search_attempts <= 3)) AND (mandatory_artist_search_last_charged_epoch IS NOT NULL) AND ((mandatory_artist_search_last_charged_epoch >= 1) AND (mandatory_artist_search_last_charged_epoch <= provider_execution_epoch)))) AND ((NOT mandatory_artist_search) OR (kind = 'provider_artist_search'::text)) AND (mandatory_artist_search OR ((mandatory_artist_search_attempts = 0) AND (mandatory_artist_search_retry_at IS NULL))))),
    CONSTRAINT operation_mutation_has_target_installation CHECK (((kind = ANY (ARRAY['publish_track_v1'::text, 'cleanup_publication_sources_v1'::text, 'retry_publication_sources_v1'::text, 'obsolete_publication_output_cleanup_v1'::text, 'refresh_genre_catalog_v1'::text, 'delete_library_v1'::text])) OR (kind = ANY (ARRAY['move_tools_root'::text, 'scan_source'::text, 'analyze_source'::text, 'cleanup_source_analysis_artifacts'::text, 'provider_release_lookup'::text, 'provider_recording_lookup'::text, 'provider_release_search'::text, 'provider_recording_search'::text, 'provider_artist_search'::text, 'provider_artist_lookup'::text, 'provider_artist_release_browse'::text, 'provider_acoustid_lookup'::text, 'matching_evaluation_v1'::text, 'matching_apply_v1'::text, 'prepare_publication_lyrics_v1'::text])) OR (state <> ALL (ARRAY['queued'::text, 'running'::text])) OR (target_installation_id IS NOT NULL))),
    CONSTRAINT operation_normalized_analysis_shape CHECK ((((kind <> 'analyze_source'::text) OR (state <> ALL (ARRAY['queued'::text, 'running'::text])) OR (source_analysis_mode IS NOT NULL)) AND (((source_analysis_mode IS NULL) OR ((kind = 'analyze_source'::text) AND (((state = ANY (ARRAY['queued'::text, 'running'::text])) AND (target_source_root_id IS NOT NULL) AND (((source_analysis_mode = 'batch'::text) AND (target_source_location_id IS NULL) AND (target_work_id IS NULL) AND (target_step IS NULL)) OR ((source_analysis_mode = 'single_step'::text) AND (target_source_location_id IS NOT NULL) AND (target_work_id IS NOT NULL) AND (target_step = ANY (ARRAY['sha256'::text, 'probe'::text, 'fingerprint'::text, 'metadata'::text]))))) OR ((state = ANY (ARRAY['succeeded'::text, 'failed'::text])) AND (target_source_root_id IS NULL) AND (target_source_location_id IS NULL) AND (target_work_id IS NULL) AND (target_step IS NULL))))) IS TRUE))),
    CONSTRAINT operation_obsolete_output_cleanup_shape_check CHECK ((((kind <> 'obsolete_publication_output_cleanup_v1'::text) OR ((input_snapshot = jsonb_build_object('operation_id', (id)::text)) AND (source_analysis_mode IS NULL) AND (target_work_id IS NULL) AND (target_step IS NULL) AND (target_installation_id IS NULL) AND (target_source_root_id IS NULL) AND (target_source_location_id IS NULL) AND (provider_source_id IS NULL) AND (provider_configuration_identity IS NULL) AND (provider_cache_key IS NULL) AND (NOT rerun_target) AND (NOT tools_read_required) AND (NOT provider_explicit_refresh))) IS TRUE)),
    CONSTRAINT operation_provider_execution_epoch_check CHECK ((provider_execution_epoch >= 0)),
    CONSTRAINT operation_provider_intent CHECK ((((kind = ANY (ARRAY['provider_release_lookup'::text, 'provider_recording_lookup'::text, 'provider_release_search'::text, 'provider_recording_search'::text, 'provider_artist_search'::text, 'provider_artist_lookup'::text, 'provider_artist_release_browse'::text, 'provider_acoustid_lookup'::text])) AND (provider_source_id IS NOT NULL) AND (COALESCE(provider_configuration_identity, ''::text) <> ''::text) AND (COALESCE(provider_cache_key, ''::text) <> ''::text)) OR ((kind <> ALL (ARRAY['provider_release_lookup'::text, 'provider_recording_lookup'::text, 'provider_release_search'::text, 'provider_recording_search'::text, 'provider_artist_search'::text, 'provider_artist_lookup'::text, 'provider_artist_release_browse'::text, 'provider_acoustid_lookup'::text])) AND (provider_source_id IS NULL) AND (provider_configuration_identity IS NULL) AND (provider_cache_key IS NULL) AND (provider_explicit_refresh = false)))),
    CONSTRAINT operation_provider_result_check CHECK (((((provider_result_revision = 0) AND (provider_result_epoch IS NULL) AND (provider_result_order IS NULL) AND (provider_result_generation IS NULL) AND (provider_result_digest IS NULL) AND (provider_result_kind IS NULL)) OR ((provider_result_revision > 0) AND ((provider_result_epoch >= 1) AND (provider_result_epoch <= provider_execution_epoch)) AND (provider_result_order > 0) AND (provider_result_generation > 0) AND (octet_length(provider_result_digest) = 32) AND (provider_result_kind = ANY (ARRAY['response'::text, 'discovery'::text, 'issue'::text])))) IS TRUE)),
    CONSTRAINT operation_publication_snapshot_check CHECK ((((kind <> ALL (ARRAY['publish_track_v1'::text, 'cleanup_publication_sources_v1'::text, 'retry_publication_sources_v1'::text])) OR ((jsonb_typeof(input_snapshot) = 'object'::text) AND ((input_snapshot -
CASE
    WHEN (kind = 'retry_publication_sources_v1'::text) THEN ARRAY['version'::text, 'position_id'::text, 'output_epoch'::text, 'original_operation_id'::text, 'original_claim_uuid'::text]
    WHEN (kind = 'publish_track_v1'::text) THEN ARRAY['version'::text, 'position_id'::text, 'output_epoch'::text, 'intent_kind'::text]
    ELSE ARRAY['version'::text, 'position_id'::text, 'output_epoch'::text]
END) = '{}'::jsonb) AND (input_snapshot ?&
CASE
    WHEN (kind = 'retry_publication_sources_v1'::text) THEN ARRAY['version'::text, 'position_id'::text, 'output_epoch'::text, 'original_operation_id'::text, 'original_claim_uuid'::text]
    ELSE ARRAY['version'::text, 'position_id'::text, 'output_epoch'::text]
END) AND (jsonb_typeof((input_snapshot -> 'version'::text)) = 'number'::text) AND ((input_snapshot ->> 'version'::text) = '1'::text) AND (jsonb_typeof((input_snapshot -> 'position_id'::text)) = 'string'::text) AND ((input_snapshot ->> 'position_id'::text) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text) AND (jsonb_typeof((input_snapshot -> 'output_epoch'::text)) = 'string'::text) AND ((input_snapshot ->> 'output_epoch'::text) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text) AND (((kind = 'publish_track_v1'::text) AND (input_snapshot ? 'intent_kind'::text) AND (jsonb_typeof((input_snapshot -> 'intent_kind'::text)) = 'string'::text) AND ((input_snapshot ->> 'intent_kind'::text) = ANY (ARRAY['audio'::text, 'rewrite'::text, 'delete'::text, 'reorganize'::text]))) OR ((kind = 'cleanup_publication_sources_v1'::text) AND (NOT (input_snapshot ? 'intent_kind'::text))) OR ((kind = 'retry_publication_sources_v1'::text) AND (jsonb_typeof((input_snapshot -> 'original_operation_id'::text)) = 'string'::text) AND ((input_snapshot ->> 'original_operation_id'::text) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text) AND (jsonb_typeof((input_snapshot -> 'original_claim_uuid'::text)) = 'string'::text) AND ((input_snapshot ->> 'original_claim_uuid'::text) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text))))) IS TRUE)),
    CONSTRAINT operation_source_analysis_mode_valid CHECK (((source_analysis_mode IS NULL) OR (source_analysis_mode = ANY (ARRAY['batch'::text, 'single_step'::text])))),
    CONSTRAINT operation_source_analysis_selectors_kind CHECK (((source_analysis_mode IS NULL) OR (kind = 'analyze_source'::text))),
    CONSTRAINT operation_source_analysis_target_shape CHECK ((((kind = ANY (ARRAY['publish_track_v1'::text, 'cleanup_publication_sources_v1'::text, 'retry_publication_sources_v1'::text])) AND (source_analysis_mode IS NULL) AND (target_work_id IS NULL) AND (target_step IS NULL) AND (NOT rerun_target) AND (target_installation_id IS NULL) AND (target_source_root_id IS NULL) AND (target_source_location_id IS NULL) AND (provider_source_id IS NULL) AND (provider_configuration_identity IS NULL) AND (provider_cache_key IS NULL) AND (NOT provider_explicit_refresh) AND ((NOT tools_read_required) OR (kind = 'publish_track_v1'::text))) OR ((kind <> ALL (ARRAY['publish_track_v1'::text, 'cleanup_publication_sources_v1'::text, 'retry_publication_sources_v1'::text])) AND ((((source_analysis_mode IS NULL) AND (target_work_id IS NULL) AND (target_step IS NULL) AND (NOT rerun_target) AND ((NOT tools_read_required) OR (kind = 'scan_source'::text))) OR ((source_analysis_mode = 'batch'::text) AND (target_work_id IS NULL) AND (target_step IS NULL) AND (NOT rerun_target)) OR ((source_analysis_mode = 'single_step'::text) AND ((((state = ANY (ARRAY['queued'::text, 'running'::text])) AND (target_work_id IS NOT NULL) AND (target_step = ANY (ARRAY['sha256'::text, 'probe'::text, 'fingerprint'::text, 'metadata'::text]))) OR ((state = ANY (ARRAY['succeeded'::text, 'failed'::text])) AND (target_work_id IS NULL) AND (target_step IS NULL))) AND ((NOT rerun_target) OR ((state = ANY (ARRAY['queued'::text, 'running'::text])) AND (target_step = 'fingerprint'::text)) OR ((state = ANY (ARRAY['succeeded'::text, 'failed'::text])) AND (target_work_id IS NULL) AND (target_step IS NULL)))))) IS TRUE)))),
    CONSTRAINT operation_state_check CHECK ((state = ANY (ARRAY['queued'::text, 'running'::text, 'failed'::text, 'succeeded'::text]))),
    CONSTRAINT operation_target_identity CHECK (((kind = ANY (ARRAY['publish_track_v1'::text, 'cleanup_publication_sources_v1'::text, 'retry_publication_sources_v1'::text, 'obsolete_publication_output_cleanup_v1'::text, 'refresh_genre_catalog_v1'::text, 'delete_library_v1'::text])) OR (kind = ANY (ARRAY['move_tools_root'::text, 'scan_source'::text, 'analyze_source'::text, 'cleanup_source_analysis_artifacts'::text, 'provider_release_lookup'::text, 'provider_recording_lookup'::text, 'provider_release_search'::text, 'provider_recording_search'::text, 'provider_artist_search'::text, 'provider_artist_lookup'::text, 'provider_artist_release_browse'::text, 'provider_acoustid_lookup'::text, 'matching_evaluation_v1'::text, 'matching_apply_v1'::text, 'prepare_publication_lyrics_v1'::text])) OR (COALESCE((input_snapshot ->> 'target_identity'::text), ''::text) <> ''::text)))
);


--
-- Name: operation_completion_receipt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.operation_completion_receipt (
    operation_id uuid NOT NULL,
    kind text NOT NULL,
    stage text NOT NULL,
    created_at timestamp with time zone NOT NULL,
    updated_at timestamp with time zone NOT NULL,
    finished_at timestamp with time zone NOT NULL
);


--
-- Name: operation_delivery_diagnostic; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.operation_delivery_diagnostic (
    operation_id uuid NOT NULL,
    operation_attempt integer NOT NULL,
    river_job_id bigint NOT NULL,
    river_attempt integer NOT NULL,
    river_attempted_at timestamp with time zone NOT NULL,
    provider_execution_epoch integer,
    business_failed boolean NOT NULL,
    terminal_failure boolean NOT NULL,
    facts jsonb NOT NULL,
    CONSTRAINT operation_delivery_diagnostic_check CHECK (((provider_execution_epoch IS NULL) OR (business_failed AND terminal_failure))),
    CONSTRAINT operation_delivery_diagnostic_facts_check CHECK (((jsonb_typeof(facts) = 'object'::text) AND (octet_length((facts)::text) <= 2048))),
    CONSTRAINT operation_delivery_diagnostic_operation_attempt_check CHECK ((operation_attempt > 0)),
    CONSTRAINT operation_delivery_diagnostic_provider_execution_epoch_check CHECK ((provider_execution_epoch > 0)),
    CONSTRAINT operation_delivery_diagnostic_river_attempt_check CHECK ((river_attempt > 0)),
    CONSTRAINT operation_delivery_diagnostic_river_job_id_check CHECK ((river_job_id > 0))
);


--
-- Name: operation_source_work_hold; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.operation_source_work_hold (
    operation_id uuid NOT NULL,
    work_id uuid NOT NULL
);


--
-- Name: operation_tool_read_hold; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.operation_tool_read_hold (
    operation_id uuid NOT NULL,
    installation_id uuid NOT NULL
);


--
-- Name: output_reset_journal; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.output_reset_journal (
    token uuid NOT NULL,
    state text NOT NULL,
    old_root text NOT NULL,
    new_root text NOT NULL,
    created_directories text[] DEFAULT '{}'::text[] NOT NULL,
    directory_manifest jsonb DEFAULT '[]'::jsonb NOT NULL,
    cleanup_outcomes jsonb DEFAULT '{"invalidated_artifact_ids": [], "removed_candidate_operation_ids": []}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT output_reset_journal_check CHECK ((old_root <> new_root)),
    CONSTRAINT output_reset_journal_state_check CHECK ((state = ANY (ARRAY['preparing'::text, 'committed'::text, 'finished'::text])))
);


--
-- Name: position_source_authority; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.position_source_authority (
    position_id uuid NOT NULL,
    mode text NOT NULL,
    revision uuid NOT NULL,
    publication_epoch uuid NOT NULL,
    publication_generation uuid NOT NULL,
    source_location_id uuid NOT NULL,
    media_variant_id uuid NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT position_source_authority_mode_check CHECK ((mode = ANY (ARRAY['manual'::text, 'automatic'::text])))
);


--
-- Name: provider; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider (
    id uuid NOT NULL,
    code text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT provider_code_check CHECK ((length(btrim(code)) > 0))
);


--
-- Name: provider_artist; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_artist (
    id uuid NOT NULL,
    provider_id uuid NOT NULL,
    provider_key text NOT NULL,
    name text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    raw_source jsonb DEFAULT '{}'::jsonb NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    binding_provider_key text GENERATED ALWAYS AS (lower(provider_key)) STORED NOT NULL,
    CONSTRAINT provider_artist_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT provider_artist_raw_source_check CHECK ((jsonb_typeof(raw_source) = ANY (ARRAY['object'::text, 'array'::text])))
);


--
-- Name: provider_artist_card_delivery; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_artist_card_delivery (
    river_job_id bigint NOT NULL,
    provider_source_id uuid NOT NULL,
    configuration_identity text NOT NULL,
    artist_mbid uuid NOT NULL,
    renew_on_failure boolean DEFAULT false NOT NULL
);


--
-- Name: provider_artist_discography; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_artist_discography (
    provider_source_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    configuration_identity text NOT NULL,
    artist_mbid uuid NOT NULL,
    release_count integer NOT NULL,
    completed_at timestamp with time zone NOT NULL,
    release_mbids jsonb NOT NULL,
    release_hints jsonb NOT NULL,
    content_revision bigint NOT NULL,
    last_verified_at timestamp with time zone NOT NULL,
    receipt_capture_count bigint DEFAULT 0 NOT NULL,
    CONSTRAINT provider_artist_discography_configuration_identity_check CHECK ((length(btrim(configuration_identity)) > 0)),
    CONSTRAINT provider_artist_discography_membership_check CHECK (((content_revision > 0) AND public.valid_artist_discography_release_mbids(release_mbids) AND
CASE
    WHEN (jsonb_typeof(release_mbids) = 'array'::text) THEN (jsonb_array_length(release_mbids) = release_count)
    ELSE false
END AND
CASE
    WHEN (jsonb_typeof(release_hints) = 'array'::text) THEN (jsonb_array_length(release_hints) = release_count)
    ELSE false
END)),
    CONSTRAINT provider_artist_discography_receipt_capture_count_check CHECK ((receipt_capture_count >= 0)),
    CONSTRAINT provider_artist_discography_release_count_check CHECK ((release_count >= 0))
);


--
-- Name: provider_artist_discography_lease; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_artist_discography_lease (
    provider_source_id uuid NOT NULL,
    configuration_identity text CONSTRAINT provider_artist_discography_lea_configuration_identity_not_null NOT NULL,
    artist_mbid uuid NOT NULL,
    token uuid NOT NULL,
    owner_kind text NOT NULL,
    owner_id uuid NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    CONSTRAINT provider_artist_discography_lease_owner_kind_check CHECK ((owner_kind = ANY (ARRAY['operation'::text, 'inline'::text])))
);


--
-- Name: provider_fetch_order_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.provider_fetch_order_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: provider_local_artist; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_local_artist (
    provider_id uuid NOT NULL,
    provider_artist_id uuid NOT NULL,
    local_artist_id uuid NOT NULL,
    method text NOT NULL,
    policy_version text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    binding_provider_key text NOT NULL,
    binding_entity_kind text GENERATED ALWAYS AS ('artist'::text) STORED NOT NULL,
    binding_requires_live boolean GENERATED ALWAYS AS (true) STORED NOT NULL,
    CONSTRAINT provider_local_artist_check CHECK ((((method = 'manual'::text) AND (policy_version IS NULL)) OR ((method = 'automatic'::text) AND (policy_version IS NOT NULL) AND (btrim(policy_version, U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000'::text) <> ''::text)))),
    CONSTRAINT provider_local_artist_method_check CHECK ((method = ANY (ARRAY['manual'::text, 'automatic'::text])))
);


--
-- Name: provider_local_recording; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_local_recording (
    provider_id uuid NOT NULL,
    provider_recording_id uuid NOT NULL,
    local_recording_id uuid NOT NULL,
    method text NOT NULL,
    policy_version text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    binding_provider_key text NOT NULL,
    binding_entity_kind text GENERATED ALWAYS AS ('recording'::text) STORED NOT NULL,
    binding_requires_live boolean GENERATED ALWAYS AS (true) STORED NOT NULL,
    CONSTRAINT provider_local_recording_check CHECK ((((method = 'manual'::text) AND (policy_version IS NULL)) OR ((method = 'automatic'::text) AND (policy_version IS NOT NULL) AND (btrim(policy_version, U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000'::text) <> ''::text)))),
    CONSTRAINT provider_local_recording_method_check CHECK ((method = ANY (ARRAY['manual'::text, 'automatic'::text])))
);


--
-- Name: provider_local_release; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_local_release (
    provider_id uuid NOT NULL,
    provider_release_id uuid NOT NULL,
    local_release_id uuid NOT NULL,
    method text NOT NULL,
    policy_version text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    binding_provider_key text NOT NULL,
    binding_entity_kind text GENERATED ALWAYS AS ('release'::text) STORED NOT NULL,
    binding_requires_live boolean GENERATED ALWAYS AS (true) STORED NOT NULL,
    CONSTRAINT provider_local_release_check CHECK ((((method = 'manual'::text) AND (policy_version IS NULL)) OR ((method = 'automatic'::text) AND (policy_version IS NOT NULL) AND (btrim(policy_version, U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000'::text) <> ''::text)))),
    CONSTRAINT provider_local_release_method_check CHECK ((method = ANY (ARRAY['manual'::text, 'automatic'::text])))
);


--
-- Name: provider_local_track; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_local_track (
    provider_id uuid NOT NULL,
    provider_track_id uuid NOT NULL,
    local_track_id uuid NOT NULL,
    method text NOT NULL,
    policy_version text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    binding_release_id uuid NOT NULL,
    binding_provider_key text NOT NULL,
    binding_entity_kind text GENERATED ALWAYS AS ('release'::text) STORED NOT NULL,
    binding_requires_live boolean GENERATED ALWAYS AS (true) STORED NOT NULL,
    CONSTRAINT provider_local_track_check CHECK ((((method = 'manual'::text) AND (policy_version IS NULL)) OR ((method = 'automatic'::text) AND (policy_version IS NOT NULL) AND (btrim(policy_version, U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000'::text) <> ''::text)))),
    CONSTRAINT provider_local_track_method_check CHECK ((method = ANY (ARRAY['manual'::text, 'automatic'::text])))
);


--
-- Name: provider_musicbrainz_enrichment; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_musicbrainz_enrichment (
    provider_source_id uuid NOT NULL,
    configuration_identity text NOT NULL,
    predecessor_kind text NOT NULL,
    predecessor_mbid uuid NOT NULL,
    content_revision bigint NOT NULL,
    next_offset integer DEFAULT 0 NOT NULL,
    settled_at timestamp with time zone,
    outstanding_deliveries jsonb DEFAULT '{}'::jsonb NOT NULL,
    CONSTRAINT provider_musicbrainz_enrichment_content_revision_check CHECK ((content_revision > 0)),
    CONSTRAINT provider_musicbrainz_enrichment_next_offset_check CHECK ((next_offset >= 0)),
    CONSTRAINT provider_musicbrainz_enrichment_predecessor_kind_check CHECK ((predecessor_kind = ANY (ARRAY['discography'::text, 'release'::text])))
);


--
-- Name: provider_musicbrainz_ttl_cooldown; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_musicbrainz_ttl_cooldown (
    provider_source_id uuid NOT NULL,
    configuration_identity text CONSTRAINT provider_musicbrainz_ttl_cooldo_configuration_identity_not_null NOT NULL,
    operation_kind text NOT NULL,
    provider_cache_key text NOT NULL,
    cooldown_until timestamp with time zone NOT NULL
);


--
-- Name: provider_recording; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_recording (
    id uuid NOT NULL,
    provider_id uuid NOT NULL,
    provider_key text NOT NULL,
    title text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    raw_source jsonb DEFAULT '{}'::jsonb NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    binding_provider_key text GENERATED ALWAYS AS (lower(provider_key)) STORED NOT NULL,
    CONSTRAINT provider_recording_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT provider_recording_raw_source_check CHECK ((jsonb_typeof(raw_source) = ANY (ARRAY['object'::text, 'array'::text])))
);


--
-- Name: provider_release; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_release (
    id uuid NOT NULL,
    provider_id uuid NOT NULL,
    provider_key text NOT NULL,
    title text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    raw_source jsonb DEFAULT '{}'::jsonb NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    binding_provider_key text GENERATED ALWAYS AS (lower(provider_key)) STORED NOT NULL,
    CONSTRAINT provider_release_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT provider_release_raw_source_check CHECK ((jsonb_typeof(raw_source) = ANY (ARRAY['object'::text, 'array'::text])))
);


--
-- Name: provider_release_artist_credit; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_release_artist_credit (
    provider_id uuid NOT NULL,
    release_id uuid NOT NULL,
    "position" integer NOT NULL,
    artist_id uuid NOT NULL,
    name_join_phrase text DEFAULT ''::text NOT NULL,
    present boolean DEFAULT true NOT NULL,
    authority smallint DEFAULT 0 NOT NULL,
    fetch_order bigint DEFAULT 0 NOT NULL,
    credit_name text DEFAULT ''::text NOT NULL,
    CONSTRAINT provider_release_artist_credit_authority_check CHECK ((authority >= 0)),
    CONSTRAINT provider_release_artist_credit_fetch_order_check CHECK ((fetch_order >= 0)),
    CONSTRAINT provider_release_artist_credit_position_check CHECK (("position" >= 0))
);


--
-- Name: provider_release_track; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_release_track (
    id uuid NOT NULL,
    provider_id uuid NOT NULL,
    release_id uuid NOT NULL,
    recording_id uuid NOT NULL,
    medium integer,
    "position" integer,
    displayed_number text NOT NULL,
    present boolean DEFAULT true NOT NULL,
    authority smallint DEFAULT 0 NOT NULL,
    fetch_order bigint DEFAULT 0 NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    CONSTRAINT provider_release_track_authority_check CHECK ((authority >= 0)),
    CONSTRAINT provider_release_track_check CHECK ((present = ((medium IS NOT NULL) AND ("position" IS NOT NULL)))),
    CONSTRAINT provider_release_track_fetch_order_check CHECK ((fetch_order >= 0)),
    CONSTRAINT provider_release_track_medium_check CHECK ((medium >= 0)),
    CONSTRAINT provider_release_track_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT provider_release_track_position_check CHECK (("position" >= 0))
);


--
-- Name: provider_response_cache; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_response_cache (
    provider_source_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    cache_key text NOT NULL,
    payload jsonb,
    fetched_at timestamp with time zone,
    revision text,
    generation bigint DEFAULT 0 NOT NULL,
    fetch_order bigint DEFAULT 0 NOT NULL,
    accepted_generation bigint,
    accepted_payload_sha256 bytea,
    accepted_configuration_identity text,
    lookup_issue_generation bigint,
    lookup_issue_status text,
    lookup_issue_replacement uuid,
    delivery_replay_count bigint DEFAULT 0 NOT NULL,
    CONSTRAINT provider_response_cache_accepted_configuration_check CHECK (((accepted_configuration_identity IS NULL) OR ((accepted_configuration_identity <> ''::text) AND (accepted_generation IS NOT NULL)))),
    CONSTRAINT provider_response_cache_accepted_payload_check CHECK ((((accepted_generation IS NULL) AND (accepted_payload_sha256 IS NULL)) OR ((accepted_generation IS NOT NULL) AND (accepted_generation > 0) AND (accepted_payload_sha256 IS NOT NULL) AND (octet_length(accepted_payload_sha256) = 32)))),
    CONSTRAINT provider_response_cache_check CHECK (((payload IS NULL) = (fetched_at IS NULL))),
    CONSTRAINT provider_response_cache_delivery_replay_count_check CHECK ((delivery_replay_count >= 0)),
    CONSTRAINT provider_response_cache_fetch_order_check CHECK ((fetch_order >= 0)),
    CONSTRAINT provider_response_cache_generation_check CHECK ((generation >= 0)),
    CONSTRAINT provider_response_cache_lookup_issue_check CHECK ((((lookup_issue_generation IS NULL) AND (lookup_issue_status IS NULL) AND (lookup_issue_replacement IS NULL)) OR ((lookup_issue_generation IS NOT NULL) AND (lookup_issue_generation > 0) AND (lookup_issue_generation IS DISTINCT FROM accepted_generation) AND (lookup_issue_status IS NOT NULL) AND (((lookup_issue_status = 'not_found'::text) AND (lookup_issue_replacement IS NULL)) OR ((lookup_issue_status = 'replacement_pending'::text) AND (lookup_issue_replacement IS NOT NULL)))))),
    CONSTRAINT provider_response_cache_payload_check CHECK (((payload IS NULL) OR (jsonb_typeof(payload) = ANY (ARRAY['object'::text, 'array'::text]))))
);


--
-- Name: provider_source; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_source (
    id uuid NOT NULL,
    provider_id uuid NOT NULL,
    namespace text NOT NULL,
    endpoint text NOT NULL,
    configuration_identity text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT provider_source_namespace_check CHECK ((length(btrim(namespace)) > 0))
);


--
-- Name: provider_source_entity; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_source_entity (
    provider_source_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    entity_kind text NOT NULL,
    provider_key text NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    fields jsonb DEFAULT '{}'::jsonb NOT NULL,
    field_evidence jsonb DEFAULT '{}'::jsonb NOT NULL,
    raw_source jsonb DEFAULT '{}'::jsonb NOT NULL,
    authority smallint NOT NULL,
    complete boolean DEFAULT false NOT NULL,
    fetch_order bigint NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    content_revision bigint,
    last_successful_check_at timestamp with time zone,
    CONSTRAINT provider_source_entity_authority_check CHECK ((authority >= 0)),
    CONSTRAINT provider_source_entity_content_revision_check CHECK ((((content_revision IS NULL) AND (last_successful_check_at IS NULL)) OR ((content_revision IS NOT NULL) AND (content_revision > 0) AND (last_successful_check_at IS NOT NULL)))),
    CONSTRAINT provider_source_entity_entity_kind_check CHECK ((entity_kind = ANY (ARRAY['artist'::text, 'release'::text, 'recording'::text]))),
    CONSTRAINT provider_source_entity_fetch_order_check CHECK ((fetch_order >= 0)),
    CONSTRAINT provider_source_entity_field_evidence_check CHECK ((jsonb_typeof(field_evidence) = 'object'::text)),
    CONSTRAINT provider_source_entity_fields_check CHECK ((jsonb_typeof(fields) = 'object'::text)),
    CONSTRAINT provider_source_entity_provider_key_check CHECK ((length(btrim(provider_key)) > 0)),
    CONSTRAINT provider_source_entity_raw_source_check CHECK ((jsonb_typeof(raw_source) = ANY (ARRAY['object'::text, 'array'::text])))
);


--
-- Name: provider_source_entity_change; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_source_entity_change (
    provider_source_id uuid NOT NULL,
    entity_kind text NOT NULL,
    provider_key text NOT NULL,
    content_revision bigint NOT NULL,
    changed_at timestamp with time zone NOT NULL,
    CONSTRAINT provider_source_entity_change_content_revision_check CHECK ((content_revision > 0))
);


--
-- Name: provider_source_release_artist_credit; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_source_release_artist_credit (
    provider_source_id uuid CONSTRAINT provider_source_release_artist_cred_provider_source_id_not_null NOT NULL,
    provider_id uuid NOT NULL,
    release_id uuid NOT NULL,
    "position" integer NOT NULL,
    artist_id uuid NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    name_join_phrase text DEFAULT ''::text NOT NULL,
    present boolean DEFAULT true NOT NULL,
    authority smallint NOT NULL,
    fetch_order bigint NOT NULL,
    CONSTRAINT provider_source_release_artist_credit_authority_check CHECK ((authority >= 0)),
    CONSTRAINT provider_source_release_artist_credit_fetch_order_check CHECK ((fetch_order >= 0)),
    CONSTRAINT provider_source_release_artist_credit_position_check CHECK (("position" >= 0))
);


--
-- Name: provider_source_release_track; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_source_release_track (
    provider_source_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    track_id uuid NOT NULL,
    release_id uuid NOT NULL,
    recording_id uuid NOT NULL,
    medium integer NOT NULL,
    "position" integer NOT NULL,
    displayed_number text NOT NULL,
    present boolean DEFAULT true NOT NULL,
    authority smallint NOT NULL,
    fetch_order bigint NOT NULL,
    CONSTRAINT provider_source_release_track_authority_check CHECK ((authority >= 0)),
    CONSTRAINT provider_source_release_track_fetch_order_check CHECK ((fetch_order >= 0)),
    CONSTRAINT provider_source_release_track_medium_check CHECK ((medium >= 0)),
    CONSTRAINT provider_source_release_track_position_check CHECK (("position" >= 0))
);


--
-- Name: publication_attempt_cover_input; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_attempt_cover_input (
    operation_id uuid NOT NULL,
    position_id uuid NOT NULL,
    release_id uuid NOT NULL,
    authority_revision bigint NOT NULL,
    authority_mode text NOT NULL,
    state text NOT NULL,
    generation uuid,
    image_bytes bytea,
    image_mime text,
    image_sha256 bytea,
    image_size bigint,
    cover_transform_version integer,
    CONSTRAINT publication_attempt_cover_input_mode_check CHECK ((authority_mode = ANY (ARRAY['automatic'::text, 'manual'::text]))),
    CONSTRAINT publication_attempt_cover_input_revision_check CHECK ((authority_revision > 0)),
    CONSTRAINT publication_attempt_cover_input_state_check CHECK ((state = ANY (ARRAY['absent'::text, 'value'::text]))),
    CONSTRAINT publication_attempt_cover_input_tuple_check CHECK (((((state = 'absent'::text) AND (generation IS NULL) AND (image_bytes IS NULL) AND (image_mime IS NULL) AND (image_sha256 IS NULL) AND (image_size IS NULL)) OR ((state = 'value'::text) AND (generation IS NOT NULL) AND (generation <> '00000000-0000-0000-0000-000000000000'::uuid) AND (image_bytes IS NOT NULL) AND (octet_length(image_bytes) > 0) AND (image_mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text, 'image/gif'::text, 'image/tiff'::text, 'image/webp'::text, 'image/bmp'::text])) AND (image_sha256 IS NOT NULL) AND (octet_length(image_sha256) = 32) AND (image_sha256 = sha256(image_bytes)) AND (image_size = octet_length(image_bytes)) AND (image_size > 0))) IS TRUE)),
    CONSTRAINT publication_attempt_cover_input_version_check CHECK (((cover_transform_version IS NULL) OR (cover_transform_version > 0)))
);


--
-- Name: publication_automatic_album; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_automatic_album (
    apply_operation_id uuid NOT NULL,
    output_epoch uuid NOT NULL,
    release_id uuid NOT NULL,
    scope jsonb NOT NULL,
    local_layout jsonb,
    manual_receipt_request_id uuid,
    local_receipt_request_id uuid,
    receipt_operation_id uuid GENERATED ALWAYS AS (
CASE
    WHEN ((local_layout IS NULL) AND (manual_receipt_request_id IS NULL) AND (local_receipt_request_id IS NULL)) THEN apply_operation_id
    ELSE NULL::uuid
END) STORED,
    local_operation_id uuid GENERATED ALWAYS AS (
CASE
    WHEN (local_layout IS NOT NULL) THEN apply_operation_id
    ELSE NULL::uuid
END) STORED,
    album_delivery uuid NOT NULL,
    CONSTRAINT publication_automatic_album_confirmation_check CHECK ((num_nonnulls(local_layout, manual_receipt_request_id, local_receipt_request_id) <= 1)),
    CONSTRAINT publication_automatic_album_local_layout_check CHECK (((local_layout IS NULL) OR (((jsonb_typeof(local_layout) = 'object'::text) AND (jsonb_typeof((local_layout -> 'layout_target'::text)) = 'object'::text) AND ((local_layout -> 'layout_target'::text) ?& ARRAY['schema_version'::text, 'target'::text, 'captures'::text, 'grouping_revision'::text, 'pair_threshold'::text, 'policy_version'::text]) AND (jsonb_typeof((local_layout -> 'catalog_digest'::text)) = 'string'::text) AND ((local_layout ->> 'catalog_digest'::text) ~ '^[0-9a-f]{64}$'::text) AND
CASE
    WHEN (jsonb_typeof((local_layout -> 'sources'::text)) = 'array'::text) THEN ((jsonb_array_length((local_layout -> 'sources'::text)) > 0) AND (NOT jsonb_path_exists(local_layout, '$."sources"[*]?(@.type() != "object")'::jsonpath)))
    ELSE false
END) IS TRUE))),
    CONSTRAINT publication_automatic_album_scope_authorization_only CHECK ((NOT jsonb_path_exists(scope, '$[*]?(((exists (@."first_cover_demand") || exists (@."first_lyrics_demand")) || exists (@."first_lyrics_lookup")) || exists (@."prerequisites"))'::jsonpath))),
    CONSTRAINT publication_automatic_album_scope_check CHECK ((((jsonb_typeof(scope) = 'array'::text) AND (jsonb_array_length(scope) > 0)) IS TRUE))
);


--
-- Name: publication_automatic_album_cover_demand; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_automatic_album_cover_demand (
    apply_operation_id uuid CONSTRAINT publication_automatic_album_cover_d_apply_operation_id_not_null NOT NULL,
    album_delivery uuid CONSTRAINT publication_automatic_album_cover_deman_album_delivery_not_null NOT NULL,
    position_id uuid NOT NULL,
    edition_id uuid NOT NULL,
    job_id bigint,
    exhausted boolean DEFAULT false NOT NULL,
    fallback boolean DEFAULT false NOT NULL,
    CONSTRAINT publication_automatic_album_cover_demand_job_id_check CHECK (((job_id IS NULL) OR (job_id > 0)))
);


--
-- Name: publication_automatic_album_legacy_position; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_automatic_album_legacy_position (
    apply_operation_id uuid CONSTRAINT publication_automatic_album_legacy__apply_operation_id_not_null NOT NULL,
    album_delivery uuid CONSTRAINT publication_automatic_album_legacy_posi_album_delivery_not_null NOT NULL,
    position_id uuid CONSTRAINT publication_automatic_album_legacy_positio_position_id_not_null NOT NULL,
    position_job_id bigint,
    done boolean DEFAULT false NOT NULL,
    failed boolean DEFAULT false NOT NULL
);


--
-- Name: publication_automatic_album_lyrics_demand; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_automatic_album_lyrics_demand (
    apply_operation_id uuid CONSTRAINT publication_automatic_album_lyrics__apply_operation_id_not_null NOT NULL,
    album_delivery uuid CONSTRAINT publication_automatic_album_lyrics_dema_album_delivery_not_null NOT NULL,
    position_id uuid NOT NULL,
    demanded boolean DEFAULT true NOT NULL,
    lookup_key text,
    job_id bigint,
    job_delivery uuid,
    exhausted boolean DEFAULT false NOT NULL,
    CONSTRAINT publication_automatic_album_lyrics_demand_check CHECK (((job_id IS NULL) = (job_delivery IS NULL))),
    CONSTRAINT publication_automatic_album_lyrics_demand_check1 CHECK (((lookup_key IS NOT NULL) OR ((job_id IS NULL) AND (NOT exhausted)))),
    CONSTRAINT publication_automatic_album_lyrics_demand_job_id_check CHECK (((job_id IS NULL) OR (job_id > 0)))
);


--
-- Name: publication_automatic_album_position; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_automatic_album_position (
    apply_operation_id uuid CONSTRAINT publication_automatic_album_positio_apply_operation_id_not_null NOT NULL,
    position_id uuid NOT NULL,
    album_delivery uuid NOT NULL,
    position_job_id bigint,
    done boolean DEFAULT false NOT NULL,
    failed boolean DEFAULT false NOT NULL,
    CONSTRAINT publication_automatic_album_position_check CHECK ((done OR (position_job_id IS NOT NULL))),
    CONSTRAINT publication_automatic_album_position_check1 CHECK (((NOT failed) OR done)),
    CONSTRAINT publication_automatic_album_position_position_job_id_check CHECK (((position_job_id IS NULL) OR (position_job_id > 0)))
);


--
-- Name: publication_cover_derivative; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_cover_derivative (
    original_sha256 bytea NOT NULL,
    transform_version integer NOT NULL,
    state text NOT NULL,
    png_bytes bytea,
    png_sha256 bytea,
    png_size bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT publication_cover_derivative_original_check CHECK ((octet_length(original_sha256) = 32)),
    CONSTRAINT publication_cover_derivative_state_check CHECK ((state = ANY (ARRAY['ready'::text, 'unusable'::text]))),
    CONSTRAINT publication_cover_derivative_tuple_check CHECK ((((state = 'ready'::text) AND (png_bytes IS NOT NULL) AND (octet_length(png_bytes) > 0) AND (png_sha256 IS NOT NULL) AND (octet_length(png_sha256) = 32) AND (png_sha256 = sha256(png_bytes)) AND (png_size IS NOT NULL) AND (png_size = octet_length(png_bytes)) AND (png_size > 0)) OR ((state = 'unusable'::text) AND (png_bytes IS NULL) AND (png_sha256 IS NULL) AND (png_size IS NULL)))),
    CONSTRAINT publication_cover_derivative_version_check CHECK ((transform_version > 0))
);


--
-- Name: publication_execution_claim; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_execution_claim (
    operation_id uuid NOT NULL,
    application_attempt integer NOT NULL,
    river_job_id bigint NOT NULL,
    river_attempt integer NOT NULL,
    claim_uuid uuid NOT NULL,
    boot_uuid uuid NOT NULL,
    delivery_token text NOT NULL,
    epoch uuid NOT NULL,
    state text NOT NULL,
    CONSTRAINT publication_execution_claim_delivery_token_check CHECK ((delivery_token <> ''::text)),
    CONSTRAINT publication_execution_claim_river_attempt_check CHECK ((river_attempt > 0)),
    CONSTRAINT publication_execution_claim_state_check CHECK ((state = ANY (ARRAY['executing'::text, 'recovery_required'::text, 'quiescent'::text])))
);


--
-- Name: publication_first_lyrics_result; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_first_lyrics_result (
    position_id uuid NOT NULL,
    outcome text NOT NULL,
    lyrics text,
    lyrics_sha256 bytea,
    CONSTRAINT publication_first_lyrics_result_outcome_check CHECK ((((outcome = 'found'::text) AND (lyrics IS NOT NULL) AND (lyrics <> ''::text) AND (lyrics_sha256 IS NOT NULL) AND (octet_length(lyrics_sha256) = 32)) OR ((outcome = ANY (ARRAY['not_found'::text, 'no_synced_lyrics'::text, 'instrumental'::text])) AND (lyrics IS NULL) AND (lyrics_sha256 IS NULL))))
);


--
-- Name: publication_install_endpoint; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_install_endpoint (
    epoch uuid NOT NULL,
    operation_id uuid NOT NULL,
    permit_kind text NOT NULL,
    endpoint_kind text NOT NULL,
    endpoint_value text NOT NULL,
    endpoint_digest bytea NOT NULL,
    CONSTRAINT publication_install_endpoint_endpoint_kind_check CHECK ((endpoint_kind = ANY (ARRAY['position'::text, 'canonical'::text, 'path'::text]))),
    CONSTRAINT publication_install_endpoint_endpoint_value_check CHECK ((endpoint_value <> ''::text)),
    CONSTRAINT publication_install_endpoint_permit_kind_check CHECK ((permit_kind = ANY (ARRAY['ordinary'::text, 'prepared'::text])))
);


--
-- Name: publication_lyrics_lookup; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_lyrics_lookup (
    id uuid NOT NULL,
    lookup_key text NOT NULL,
    release_id uuid NOT NULL,
    position_id uuid NOT NULL,
    current_generation uuid NOT NULL,
    source_authority_revision uuid NOT NULL,
    association_id uuid NOT NULL,
    canonical_source_sha256 bytea NOT NULL,
    lookup jsonb NOT NULL,
    source_tags jsonb NOT NULL,
    state text NOT NULL,
    operation_id uuid NOT NULL,
    source text DEFAULT ''::text NOT NULL,
    lyrics text DEFAULT ''::text NOT NULL,
    sha256 text DEFAULT ''::text NOT NULL,
    warning_code text DEFAULT ''::text NOT NULL,
    safe_error text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT publication_lyrics_lookup_lookup_check CHECK ((jsonb_typeof(lookup) = 'object'::text)),
    CONSTRAINT publication_lyrics_lookup_source_tags_check CHECK ((jsonb_typeof(source_tags) = 'object'::text)),
    CONSTRAINT publication_lyrics_lookup_state_check CHECK ((state = ANY (ARRAY['queued'::text, 'running'::text, 'ready'::text, 'failed'::text])))
);


--
-- Name: publication_manual_lyrics_receipt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_manual_lyrics_receipt (
    position_id uuid NOT NULL,
    epoch uuid NOT NULL,
    desired_revision bigint NOT NULL,
    confirmed_generation uuid NOT NULL,
    published_generation uuid NOT NULL,
    desired_state text NOT NULL,
    desired_sha256 text,
    warning_code text,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT publication_manual_lyrics_receipt_revision_check CHECK ((desired_revision >= 0)),
    CONSTRAINT publication_manual_lyrics_receipt_state_check CHECK ((((desired_state = 'value'::text) AND (desired_sha256 IS NOT NULL) AND (desired_sha256 ~ '^[0-9a-f]{64}$'::text)) OR ((desired_state = 'explicit_empty'::text) AND (desired_sha256 IS NULL)))),
    CONSTRAINT publication_manual_lyrics_receipt_warning_check CHECK (((warning_code IS NULL) OR (warning_code = 'readback_mismatch'::text)))
);


--
-- Name: publication_namespace_claim; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_namespace_claim (
    id uuid NOT NULL,
    epoch uuid NOT NULL,
    key_digest bytea NOT NULL,
    canonical_key text NOT NULL,
    relative_path text NOT NULL,
    node_kind text NOT NULL,
    owner_position_id uuid,
    directory_scope_key text,
    CONSTRAINT publication_namespace_claim_canonical_key_check CHECK ((canonical_key <> ''::text)),
    CONSTRAINT publication_namespace_claim_digest_size_check CHECK ((octet_length(key_digest) = 32)),
    CONSTRAINT publication_namespace_claim_node_kind_check CHECK ((node_kind = ANY (ARRAY['file'::text, 'dir'::text]))),
    CONSTRAINT publication_namespace_claim_owner_scope_check CHECK ((((owner_position_id IS NOT NULL) AND (directory_scope_key IS NULL)) OR ((owner_position_id IS NULL) AND (directory_scope_key IS NOT NULL) AND (directory_scope_key <> ''::text)))),
    CONSTRAINT publication_namespace_claim_relative_path_check CHECK ((relative_path <> ''::text))
);


--
-- Name: publication_namespace_reservation; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_namespace_reservation (
    namespace_claim_id uuid NOT NULL,
    position_id uuid NOT NULL,
    generation uuid NOT NULL
);


--
-- Name: publication_namespace_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_namespace_state (
    singleton boolean NOT NULL,
    output_epoch uuid NOT NULL,
    CONSTRAINT publication_namespace_state_singleton_check CHECK (singleton)
);


--
-- Name: publication_ordinary_install_permit; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_ordinary_install_permit (
    token uuid NOT NULL,
    operation_id uuid NOT NULL,
    position_id uuid NOT NULL,
    epoch uuid NOT NULL,
    candidate_generation uuid CONSTRAINT publication_ordinary_install_perm_candidate_generation_not_null NOT NULL,
    application_attempt integer CONSTRAINT publication_ordinary_install_permi_application_attempt_not_null NOT NULL,
    river_job_id bigint NOT NULL,
    river_attempt integer NOT NULL,
    recovery_river_job_id bigint,
    claim_uuid uuid NOT NULL,
    boot_uuid uuid NOT NULL,
    delivery_token text NOT NULL,
    relative_path text NOT NULL,
    predecessor_position_id uuid,
    predecessor_relative_path text,
    receipt jsonb NOT NULL,
    install_scope jsonb NOT NULL,
    automatic_recovery_rearmed boolean DEFAULT false CONSTRAINT publication_ordinary_instal_automatic_recovery_rearmed_not_null NOT NULL,
    CONSTRAINT publication_ordinary_install_permit_application_attempt_check CHECK ((application_attempt > 0)),
    CONSTRAINT publication_ordinary_install_permit_check CHECK (((recovery_river_job_id > 0) AND (recovery_river_job_id <> river_job_id))),
    CONSTRAINT publication_ordinary_install_permit_check1 CHECK (((predecessor_position_id IS NULL) = (predecessor_relative_path IS NULL))),
    CONSTRAINT publication_ordinary_install_permit_delivery_token_check CHECK ((delivery_token <> ''::text)),
    CONSTRAINT publication_ordinary_install_permit_relative_path_check CHECK ((relative_path <> ''::text)),
    CONSTRAINT publication_ordinary_install_permit_river_attempt_check CHECK ((river_attempt > 0)),
    CONSTRAINT publication_ordinary_install_permit_river_job_id_check CHECK ((river_job_id > 0))
);


--
-- Name: publication_owner_revision; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_owner_revision (
    position_id uuid NOT NULL,
    revision bigint NOT NULL,
    acknowledged_revision bigint DEFAULT 0 NOT NULL,
    CONSTRAINT publication_owner_revision_revision_check CHECK ((revision > 0))
);


--
-- Name: publication_prepared_install_permit; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_prepared_install_permit (
    token uuid NOT NULL,
    operation_id uuid NOT NULL,
    position_id uuid NOT NULL,
    epoch uuid NOT NULL,
    candidate_generation uuid CONSTRAINT publication_prepared_install_perm_candidate_generation_not_null NOT NULL,
    application_attempt integer CONSTRAINT publication_prepared_install_permi_application_attempt_not_null NOT NULL,
    river_job_id bigint NOT NULL,
    river_attempt integer NOT NULL,
    claim_uuid uuid NOT NULL,
    boot_uuid uuid NOT NULL,
    delivery_token text NOT NULL,
    native_authorized boolean NOT NULL,
    candidate_receipt jsonb NOT NULL,
    result_receipt jsonb NOT NULL,
    install_scope jsonb NOT NULL,
    automatic_recovery_rearmed boolean DEFAULT false CONSTRAINT publication_prepared_instal_automatic_recovery_rearmed_not_null NOT NULL,
    CONSTRAINT publication_prepared_install_permit_application_attempt_check CHECK ((application_attempt > 0)),
    CONSTRAINT publication_prepared_install_permit_delivery_token_check CHECK ((delivery_token <> ''::text)),
    CONSTRAINT publication_prepared_install_permit_river_attempt_check CHECK ((river_attempt > 0)),
    CONSTRAINT publication_prepared_install_permit_river_job_id_check CHECK ((river_job_id > 0))
);


--
-- Name: publication_reconciliation_dirty_scope; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_reconciliation_dirty_scope (
    output_epoch uuid NOT NULL,
    position_id uuid NOT NULL,
    scope text NOT NULL,
    generation bigint NOT NULL,
    provider_delta jsonb,
    CONSTRAINT publication_reconciliation_dirty_scope_generation_check CHECK ((generation > 0)),
    CONSTRAINT publication_reconciliation_dirty_scope_scope_check CHECK ((scope <> ''::text)),
    CONSTRAINT publication_reconciliation_musicbrainz_delta_check CHECK (((provider_delta IS NULL) OR ((scope = 'musicbrainz_metadata'::text) AND (jsonb_typeof(provider_delta) = 'object'::text))))
);


--
-- Name: publication_reconciliation_request; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_reconciliation_request (
    output_epoch uuid NOT NULL,
    position_id uuid NOT NULL,
    requested_generation bigint DEFAULT 0 CONSTRAINT publication_reconciliation_reques_requested_generation_not_null NOT NULL,
    reconciled_generation bigint DEFAULT 0 CONSTRAINT publication_reconciliation_reque_reconciled_generation_not_null NOT NULL,
    requires_current boolean DEFAULT false NOT NULL,
    CONSTRAINT publication_reconciliation_request_check CHECK (((reconciled_generation >= 0) AND (reconciled_generation <= requested_generation))),
    CONSTRAINT publication_reconciliation_request_requested_generation_check CHECK ((requested_generation >= 0))
);


--
-- Name: publication_result_receipt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_result_receipt (
    operation_id uuid NOT NULL,
    application_attempt integer NOT NULL,
    position_id uuid NOT NULL,
    output_epoch uuid NOT NULL,
    generation uuid NOT NULL,
    recorded_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    receipt_order bigint NOT NULL,
    CONSTRAINT publication_result_receipt_application_attempt_check CHECK ((application_attempt > 0))
);


--
-- Name: TABLE publication_result_receipt; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.publication_result_receipt IS 'Append-only proof of a new track generation settled successfully. No historical backfill.';


--
-- Name: COLUMN publication_result_receipt.recorded_at; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.publication_result_receipt.recorded_at IS 'Database clock at receipt insertion in the settlement transaction, not filesystem or transaction commit time.';


--
-- Name: COLUMN publication_result_receipt.receipt_order; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.publication_result_receipt.receipt_order IS 'Deterministic tie-breaker for recorded_at, not concurrent commit order.';


--
-- Name: publication_result_receipt_receipt_order_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public.publication_result_receipt ALTER COLUMN receipt_order ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.publication_result_receipt_receipt_order_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: publication_root_abandonment; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_root_abandonment (
    operation_id uuid NOT NULL,
    root_id uuid NOT NULL,
    epoch uuid NOT NULL,
    position_id uuid NOT NULL,
    candidate_generation uuid NOT NULL,
    namespace_claim_ids uuid[] DEFAULT '{}'::uuid[] NOT NULL,
    evidence jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT publication_root_abandonment_evidence_object CHECK ((jsonb_typeof(evidence) = 'object'::text))
);


--
-- Name: publication_source_cleanup_hold_wait; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_source_cleanup_hold_wait (
    origin_id uuid NOT NULL,
    hold_operation_id uuid NOT NULL,
    source_location_id uuid CONSTRAINT publication_source_cleanup_hold_wai_source_location_id_not_null NOT NULL,
    work_id uuid NOT NULL
);


--
-- Name: publication_source_cleanup_request; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_source_cleanup_request (
    originating_operation_id uuid CONSTRAINT publication_source_cleanup_re_originating_operation_id_not_null NOT NULL,
    position_id uuid NOT NULL,
    output_epoch uuid NOT NULL,
    publication_generation uuid CONSTRAINT publication_source_cleanup_requ_publication_generation_not_null NOT NULL,
    requested_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    last_attempted_at timestamp with time zone,
    waiting_for_analysis boolean DEFAULT false CONSTRAINT publication_source_cleanup_reques_waiting_for_analysis_not_null NOT NULL,
    CONSTRAINT publication_source_cleanup_request_nonzero_witness CHECK (((output_epoch <> '00000000-0000-0000-0000-000000000000'::uuid) AND (publication_generation <> '00000000-0000-0000-0000-000000000000'::uuid)))
);


--
-- Name: publication_source_hold; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_source_hold (
    operation_id uuid NOT NULL,
    application_attempt integer NOT NULL,
    river_job_id bigint NOT NULL,
    epoch uuid NOT NULL,
    hold_uuid uuid NOT NULL,
    source_root_id uuid NOT NULL,
    source_location_id uuid NOT NULL,
    work_id uuid NOT NULL,
    media_variant_id uuid NOT NULL,
    configured_path text NOT NULL,
    inventory_path text NOT NULL,
    relative_path text NOT NULL,
    size_bytes bigint NOT NULL,
    mtime timestamp with time zone NOT NULL,
    receipt_track_source_id uuid,
    receipt_track_id uuid,
    receipt_compatible boolean GENERATED ALWAYS AS (
CASE
    WHEN (receipt_track_source_id IS NULL) THEN NULL::boolean
    ELSE true
END) STORED,
    CONSTRAINT publication_source_hold_attempt_check CHECK ((application_attempt > 0)),
    CONSTRAINT publication_source_hold_configured_path_check CHECK ((configured_path <> ''::text)),
    CONSTRAINT publication_source_hold_inventory_path_check CHECK ((inventory_path <> ''::text)),
    CONSTRAINT publication_source_hold_job_check CHECK ((river_job_id > 0)),
    CONSTRAINT publication_source_hold_receipt_pair_check CHECK (((receipt_track_source_id IS NULL) = (receipt_track_id IS NULL))),
    CONSTRAINT publication_source_hold_relative_path_check CHECK ((relative_path <> ''::text)),
    CONSTRAINT publication_source_hold_size_check CHECK ((size_bytes >= 0))
);


--
-- Name: publication_workspace; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_workspace (
    id uuid NOT NULL,
    root_path text NOT NULL,
    relative_path text NOT NULL,
    kind text NOT NULL,
    operation_id uuid NOT NULL,
    application_attempt integer NOT NULL,
    river_job_id bigint NOT NULL,
    river_attempt integer NOT NULL,
    claim_uuid uuid NOT NULL,
    epoch uuid NOT NULL,
    position_id uuid NOT NULL,
    candidate_generation uuid NOT NULL,
    directory_created boolean DEFAULT false NOT NULL,
    marker_size_bytes bigint,
    marker_mtime timestamp with time zone,
    cleanup_phase text DEFAULT 'pending'::text NOT NULL,
    payload_file_name text,
    payload_size_bytes bigint,
    payload_mtime timestamp with time zone,
    payload_sha256 text,
    CONSTRAINT publication_workspace_application_attempt_check CHECK ((application_attempt > 0)),
    CONSTRAINT publication_workspace_cleanup_phase CHECK (((cleanup_phase = ANY (ARRAY['pending'::text, 'payload_unlink'::text, 'marker_unlink'::text])) AND ((cleanup_phase <> 'payload_unlink'::text) OR (payload_file_name IS NOT NULL)))),
    CONSTRAINT publication_workspace_kind_check CHECK ((kind = ANY (ARRAY['ordinary'::text, 'prepared'::text]))),
    CONSTRAINT publication_workspace_marker_checkpoint CHECK ((((marker_size_bytes IS NULL) AND (marker_mtime IS NULL)) OR (directory_created AND (marker_size_bytes IS NOT NULL) AND (marker_size_bytes >= 0) AND (marker_mtime IS NOT NULL)))),
    CONSTRAINT publication_workspace_payload_receipt CHECK ((((payload_file_name IS NULL) AND (payload_size_bytes IS NULL) AND (payload_mtime IS NULL) AND (payload_sha256 IS NULL)) OR ((payload_file_name IS NOT NULL) AND ((octet_length(payload_file_name) >= 1) AND (octet_length(payload_file_name) <= 255)) AND (lower(payload_file_name) <> ALL (ARRAY['.'::text, '..'::text, '.writer'::text])) AND (payload_file_name !~ '[/\\:]'::text) AND (payload_size_bytes IS NOT NULL) AND (payload_size_bytes >= 0) AND (payload_mtime IS NOT NULL) AND isfinite(payload_mtime) AND (payload_sha256 IS NOT NULL) AND (payload_sha256 ~ '^[0-9a-f]{64}$'::text)))),
    CONSTRAINT publication_workspace_relative_path_check CHECK ((relative_path <> ''::text)),
    CONSTRAINT publication_workspace_river_attempt_check CHECK ((river_attempt > 0)),
    CONSTRAINT publication_workspace_river_job_id_check CHECK ((river_job_id > 0)),
    CONSTRAINT publication_workspace_root_path_check CHECK ((root_path <> ''::text))
);


--
-- Name: recording_artist; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.recording_artist (
    recording_id uuid NOT NULL,
    "position" integer NOT NULL,
    artist_id uuid NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    name_join_phrase text DEFAULT ''::text NOT NULL,
    role text DEFAULT ''::text NOT NULL,
    CONSTRAINT recording_artist_position_check CHECK (("position" >= 0))
);


--
-- Name: release_artist; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.release_artist (
    release_id uuid NOT NULL,
    "position" integer NOT NULL,
    artist_id uuid NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    name_join_phrase text DEFAULT ''::text NOT NULL,
    role text DEFAULT ''::text NOT NULL,
    CONSTRAINT release_artist_position_check CHECK (("position" >= 0))
);


--
-- Name: release_medium; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.release_medium (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    release_id uuid NOT NULL,
    medium integer NOT NULL,
    title text DEFAULT ''::text NOT NULL,
    format text DEFAULT ''::text NOT NULL,
    CONSTRAINT release_medium_medium_check CHECK ((medium >= 0))
);


--
-- Name: release_publication_cover; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.release_publication_cover (
    release_id uuid NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    mode text DEFAULT 'automatic'::text NOT NULL,
    selected_generation uuid,
    selected_bytes bytea,
    selected_mime text,
    selected_sha256 bytea,
    selected_size bigint,
    pending_generation uuid,
    pending_bytes bytea,
    pending_mime text,
    pending_sha256 bytea,
    pending_size bigint,
    acquisition_owner uuid,
    automatic_source_cover jsonb,
    warning text,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT release_publication_cover_acquisition_mode_check CHECK ((((acquisition_owner IS NULL) OR (mode = 'automatic'::text)) IS TRUE)),
    CONSTRAINT release_publication_cover_acquisition_owner_check CHECK ((((acquisition_owner IS NULL) OR (acquisition_owner <> '00000000-0000-0000-0000-000000000000'::uuid)) IS TRUE)),
    CONSTRAINT release_publication_cover_manual_pending_check CHECK ((((pending_generation IS NULL) OR (mode = 'manual'::text)) IS TRUE)),
    CONSTRAINT release_publication_cover_mode_check CHECK ((mode = ANY (ARRAY['automatic'::text, 'manual'::text]))),
    CONSTRAINT release_publication_cover_pending_tuple_check CHECK (((((pending_generation IS NULL) AND (pending_bytes IS NULL) AND (pending_mime IS NULL) AND (pending_sha256 IS NULL) AND (pending_size IS NULL)) OR ((pending_generation IS NOT NULL) AND (pending_generation <> '00000000-0000-0000-0000-000000000000'::uuid) AND (pending_bytes IS NOT NULL) AND (octet_length(pending_bytes) > 0) AND (pending_mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text, 'image/gif'::text, 'image/tiff'::text, 'image/webp'::text, 'image/bmp'::text])) AND (pending_sha256 IS NOT NULL) AND (octet_length(pending_sha256) = 32) AND (pending_sha256 = sha256(pending_bytes)) AND (pending_size = octet_length(pending_bytes)) AND (pending_size > 0))) IS TRUE)),
    CONSTRAINT release_publication_cover_revision_check CHECK ((revision > 0)),
    CONSTRAINT release_publication_cover_selected_tuple_check CHECK (((((selected_generation IS NULL) AND (selected_bytes IS NULL) AND (selected_mime IS NULL) AND (selected_sha256 IS NULL) AND (selected_size IS NULL)) OR ((selected_generation IS NOT NULL) AND (selected_generation <> '00000000-0000-0000-0000-000000000000'::uuid) AND (selected_bytes IS NOT NULL) AND (octet_length(selected_bytes) > 0) AND (selected_mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text, 'image/gif'::text, 'image/tiff'::text, 'image/webp'::text, 'image/bmp'::text])) AND (selected_sha256 IS NOT NULL) AND (octet_length(selected_sha256) = 32) AND (selected_sha256 = sha256(selected_bytes)) AND (selected_size = octet_length(selected_bytes)) AND (selected_size > 0))) IS TRUE)),
    CONSTRAINT release_publication_cover_warning_check CHECK (((warning IS NULL) OR (length(warning) > 0)))
);


--
-- Name: release_track; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.release_track (
    release_id uuid NOT NULL,
    "position" integer NOT NULL,
    track_id uuid NOT NULL,
    recording_id uuid,
    medium integer DEFAULT 0 NOT NULL,
    displayed_number text DEFAULT ''::text NOT NULL,
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    metadata_revision bigint DEFAULT 1 NOT NULL,
    primary_artist_id uuid,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    duration_ms bigint,
    CONSTRAINT release_track_duration_ms_check CHECK (((duration_ms IS NULL) OR (duration_ms >= 0))),
    CONSTRAINT release_track_medium_check CHECK ((medium >= 0)),
    CONSTRAINT release_track_metadata_object_check CHECK ((jsonb_typeof(metadata) = 'object'::text)),
    CONSTRAINT release_track_metadata_revision_check CHECK ((metadata_revision >= 1)),
    CONSTRAINT release_track_position_check CHECK (("position" >= 0))
);


--
-- Name: scan_pipeline_album; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scan_pipeline_album (
    apply_operation_id uuid NOT NULL,
    job_id bigint NOT NULL,
    completed_at timestamp with time zone,
    failed boolean DEFAULT false NOT NULL,
    artwork_failure_reason text,
    artwork_failure_release_id uuid,
    lyrics_failure_release_id uuid,
    manual_failure_reason text,
    manual_failure_release_id uuid,
    manual_failure_position_id uuid,
    CONSTRAINT scan_pipeline_album_artwork_failure_check CHECK (
CASE
    WHEN (artwork_failure_reason IS NULL) THEN (artwork_failure_release_id IS NULL)
    ELSE ((artwork_failure_reason = 'automatic_album_cover_unavailable'::text) AND (artwork_failure_release_id IS NOT NULL) AND failed AND (completed_at IS NOT NULL))
END),
    CONSTRAINT scan_pipeline_album_lyrics_failure_check CHECK (((lyrics_failure_release_id IS NULL) OR (failed AND (completed_at IS NOT NULL) AND (artwork_failure_reason IS NULL)))),
    CONSTRAINT scan_pipeline_album_manual_failure_check CHECK (
CASE
    WHEN (manual_failure_reason IS NULL) THEN ((manual_failure_release_id IS NULL) AND (manual_failure_position_id IS NULL))
    ELSE ((manual_failure_reason = ANY (ARRAY['automatic_album_manual_source_required'::text, 'automatic_album_manual_lyrics_required'::text])) AND (manual_failure_release_id IS NOT NULL) AND (manual_failure_position_id IS NOT NULL) AND (completed_at IS NOT NULL) AND (NOT failed) AND (artwork_failure_reason IS NULL) AND (lyrics_failure_release_id IS NULL))
END)
);


--
-- Name: scan_pipeline_analysis; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scan_pipeline_analysis (
    scan_operation_id uuid NOT NULL,
    scan_attempt integer NOT NULL,
    work_id uuid NOT NULL,
    step text NOT NULL,
    operation_id uuid,
    outcome text,
    safe_error text,
    settled_at timestamp with time zone,
    CONSTRAINT scan_pipeline_analysis_outcome_check CHECK ((outcome = ANY (ARRAY['succeeded'::text, 'failed'::text, 'skipped'::text, 'superseded'::text]))),
    CONSTRAINT scan_pipeline_analysis_step_check CHECK ((step = ANY (ARRAY['sha256'::text, 'probe'::text, 'fingerprint'::text, 'metadata'::text])))
);


--
-- Name: scan_pipeline_folder; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scan_pipeline_folder (
    scan_operation_id uuid NOT NULL,
    scan_attempt integer NOT NULL,
    root_id uuid NOT NULL,
    folder text NOT NULL,
    pending boolean DEFAULT true NOT NULL
);


--
-- Name: scan_pipeline_match_admission; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scan_pipeline_match_admission (
    group_id uuid NOT NULL,
    generation bigint NOT NULL,
    run_id uuid,
    acknowledged_at timestamp with time zone,
    manual boolean DEFAULT false NOT NULL
);


--
-- Name: scan_pipeline_match_followup; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scan_pipeline_match_followup (
    parent_run_id uuid NOT NULL,
    group_id uuid NOT NULL,
    generation bigint NOT NULL
);


--
-- Name: scan_pipeline_match_request; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scan_pipeline_match_request (
    scan_operation_id uuid NOT NULL,
    scan_attempt integer NOT NULL,
    group_id uuid NOT NULL,
    generation bigint NOT NULL,
    manual boolean NOT NULL
);


--
-- Name: scan_pipeline_match_review; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scan_pipeline_match_review (
    run_id uuid NOT NULL,
    group_id uuid NOT NULL
);


--
-- Name: scan_pipeline_operation_end; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scan_pipeline_operation_end (
    operation_id uuid NOT NULL,
    stage text NOT NULL,
    settled_at timestamp with time zone NOT NULL,
    manual boolean DEFAULT false NOT NULL
);


--
-- Name: scan_pipeline_publication; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scan_pipeline_publication (
    parent_operation_id uuid NOT NULL,
    operation_id uuid NOT NULL
);


--
-- Name: scan_pipeline_publication_request; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scan_pipeline_publication_request (
    parent_operation_id uuid NOT NULL,
    output_epoch uuid NOT NULL,
    position_id uuid NOT NULL,
    generation bigint NOT NULL,
    settled_at timestamp with time zone,
    manual boolean DEFAULT false NOT NULL,
    CONSTRAINT scan_pipeline_publication_request_check CHECK (((NOT manual) OR (settled_at IS NOT NULL))),
    CONSTRAINT scan_pipeline_publication_request_generation_check CHECK ((generation > 0))
);


--
-- Name: scan_pipeline_recheck_completion; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scan_pipeline_recheck_completion (
    parent_run_id uuid NOT NULL,
    settled_at timestamp with time zone NOT NULL
);


--
-- Name: scan_pipeline_run; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scan_pipeline_run (
    scan_operation_id uuid NOT NULL,
    scan_attempt integer NOT NULL,
    started_at timestamp with time zone NOT NULL,
    scan_finished_at timestamp with time zone,
    scan_safe_error text,
    grouping_pending boolean DEFAULT false NOT NULL,
    grouped_at timestamp with time zone,
    result jsonb,
    CONSTRAINT scan_pipeline_run_scan_attempt_check CHECK ((scan_attempt > 0))
);


--
-- Name: source_analysis_artifact; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_analysis_artifact (
    id uuid NOT NULL,
    work_id uuid NOT NULL,
    relative_output_path text NOT NULL,
    source_size_bytes bigint NOT NULL,
    source_mtime timestamp with time zone NOT NULL,
    owner_operation_id uuid NOT NULL,
    owner_operation_attempt integer NOT NULL,
    owner_job_id bigint NOT NULL,
    state text NOT NULL,
    cleanup_error text,
    cleanup_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    requested_steps text[] DEFAULT '{}'::text[] NOT NULL,
    requested_steps_known boolean DEFAULT false NOT NULL,
    staged_size_bytes bigint,
    staged_mtime timestamp with time zone,
    CONSTRAINT source_analysis_artifact_check CHECK ((((state = 'cleanup_failed'::text) AND (cleanup_error IS NOT NULL) AND (cleanup_error <> ''::text) AND (cleanup_at IS NOT NULL)) OR ((state <> 'cleanup_failed'::text) AND (cleanup_error IS NULL) AND (cleanup_at IS NULL)))),
    CONSTRAINT source_analysis_artifact_owner_operation_attempt_check CHECK ((owner_operation_attempt > 0)),
    CONSTRAINT source_analysis_artifact_relative_output_path_check CHECK (((relative_output_path <> ''::text) AND (relative_output_path !~ '(^/|(^|/)\.\.?(/|$))'::text))),
    CONSTRAINT source_analysis_artifact_requested_steps_check CHECK ((requested_steps <@ ARRAY['sha256'::text, 'probe'::text, 'fingerprint'::text, 'metadata'::text])),
    CONSTRAINT source_analysis_artifact_requested_steps_order CHECK ((((array_position(requested_steps, 'sha256'::text) IS NULL) OR (array_position(requested_steps, 'probe'::text) IS NULL) OR (array_position(requested_steps, 'sha256'::text) < array_position(requested_steps, 'probe'::text))) AND ((array_position(requested_steps, 'sha256'::text) IS NULL) OR (array_position(requested_steps, 'fingerprint'::text) IS NULL) OR (array_position(requested_steps, 'sha256'::text) < array_position(requested_steps, 'fingerprint'::text))) AND ((array_position(requested_steps, 'sha256'::text) IS NULL) OR (array_position(requested_steps, 'metadata'::text) IS NULL) OR (array_position(requested_steps, 'sha256'::text) < array_position(requested_steps, 'metadata'::text))) AND ((array_position(requested_steps, 'probe'::text) IS NULL) OR (array_position(requested_steps, 'fingerprint'::text) IS NULL) OR (array_position(requested_steps, 'probe'::text) < array_position(requested_steps, 'fingerprint'::text))) AND ((array_position(requested_steps, 'probe'::text) IS NULL) OR (array_position(requested_steps, 'metadata'::text) IS NULL) OR (array_position(requested_steps, 'probe'::text) < array_position(requested_steps, 'metadata'::text))) AND ((array_position(requested_steps, 'fingerprint'::text) IS NULL) OR (array_position(requested_steps, 'metadata'::text) IS NULL) OR (array_position(requested_steps, 'fingerprint'::text) < array_position(requested_steps, 'metadata'::text))))),
    CONSTRAINT source_analysis_artifact_requested_steps_unique CHECK (((cardinality(array_positions(requested_steps, 'sha256'::text)) <= 1) AND (cardinality(array_positions(requested_steps, 'probe'::text)) <= 1) AND (cardinality(array_positions(requested_steps, 'fingerprint'::text)) <= 1) AND (cardinality(array_positions(requested_steps, 'metadata'::text)) <= 1))),
    CONSTRAINT source_analysis_artifact_source_size_bytes_check CHECK ((source_size_bytes >= 0)),
    CONSTRAINT source_analysis_artifact_staged_version_check CHECK ((((staged_size_bytes IS NULL) AND (staged_mtime IS NULL)) OR ((staged_size_bytes IS NOT NULL) AND (staged_mtime IS NOT NULL) AND (staged_size_bytes = source_size_bytes) AND (state <> 'acquiring'::text)))),
    CONSTRAINT source_analysis_artifact_state_check CHECK ((state = ANY (ARRAY['acquiring'::text, 'ready'::text, 'cleanup_eligible'::text, 'cleanup_failed'::text]))),
    CONSTRAINT source_analysis_artifact_unknown_requested_steps_empty CHECK ((requested_steps_known OR (cardinality(requested_steps) = 0)))
);


--
-- Name: source_analysis_artifact_cleanup_item; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_analysis_artifact_cleanup_item (
    artifact_id uuid NOT NULL,
    operation_id uuid NOT NULL,
    operation_attempt integer CONSTRAINT source_analysis_artifact_cleanup_ite_operation_attempt_not_null NOT NULL,
    job_id bigint NOT NULL,
    relative_output_path text CONSTRAINT source_analysis_artifact_cleanup__relative_output_path_not_null NOT NULL,
    state text NOT NULL,
    safe_error text,
    claimed_at timestamp with time zone DEFAULT now() NOT NULL,
    finished_at timestamp with time zone,
    CONSTRAINT source_analysis_artifact_cleanup_ite_relative_output_path_check CHECK ((relative_output_path <> ''::text)),
    CONSTRAINT source_analysis_artifact_cleanup_item_check CHECK ((((state = 'claimed'::text) AND (finished_at IS NULL)) OR ((state = ANY (ARRAY['succeeded'::text, 'failed'::text])) AND (finished_at IS NOT NULL)))),
    CONSTRAINT source_analysis_artifact_cleanup_item_check1 CHECK ((((state = 'failed'::text) AND (safe_error IS NOT NULL) AND (safe_error <> ''::text)) OR ((state <> 'failed'::text) AND (safe_error IS NULL)))),
    CONSTRAINT source_analysis_artifact_cleanup_item_job_id_check CHECK ((job_id > 0)),
    CONSTRAINT source_analysis_artifact_cleanup_item_operation_attempt_check CHECK ((operation_attempt > 0)),
    CONSTRAINT source_analysis_artifact_cleanup_item_state_check CHECK ((state = ANY (ARRAY['claimed'::text, 'succeeded'::text, 'failed'::text])))
);


--
-- Name: source_analysis_step; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_analysis_step (
    work_id uuid NOT NULL,
    step text NOT NULL,
    state text NOT NULL,
    step_attempt integer DEFAULT 0 NOT NULL,
    safe_error text,
    skip_reason text,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    execution_operation_id uuid,
    execution_operation_attempt integer,
    execution_job_id bigint,
    last_operation_id uuid,
    success_sha_variant_id uuid,
    success_probe_variant_id uuid,
    success_fingerprint_result_id uuid,
    success_reuse_origin text,
    input_snapshot jsonb,
    success_metadata_result_id uuid,
    CONSTRAINT source_analysis_step_active_has_execution CHECK (((state <> ALL (ARRAY['queued'::text, 'running'::text])) OR (execution_operation_id IS NOT NULL))),
    CONSTRAINT source_analysis_step_active_input_snapshot CHECK (((state <> ALL (ARRAY['queued'::text, 'running'::text])) OR ((input_snapshot IS NOT NULL) AND (jsonb_typeof(input_snapshot) = 'object'::text) AND
CASE
    WHEN (jsonb_typeof(input_snapshot) = 'object'::text) THEN ((((((((input_snapshot - 'schema_version'::text) - 'mode'::text) - 'work_ids'::text) - 'target_work_id'::text) - 'target_step'::text) - 'rerun_target'::text) - 'analysis_policy_version'::text) = '{}'::jsonb)
    ELSE false
END AND (NOT (jsonb_typeof((input_snapshot -> 'schema_version'::text)) IS DISTINCT FROM 'number'::text)) AND (NOT ((input_snapshot ->> 'schema_version'::text) IS DISTINCT FROM '1'::text)) AND (NOT ((input_snapshot ->> 'mode'::text) IS DISTINCT FROM 'single_step'::text)) AND (NOT (jsonb_typeof((input_snapshot -> 'work_ids'::text)) IS DISTINCT FROM 'array'::text)) AND
CASE
    WHEN (jsonb_typeof((input_snapshot -> 'work_ids'::text)) = 'array'::text) THEN (jsonb_array_length((input_snapshot -> 'work_ids'::text)) = 1)
    ELSE false
END AND (NOT (((input_snapshot -> 'work_ids'::text) ->> 0) IS DISTINCT FROM (work_id)::text)) AND (NOT ((input_snapshot ->> 'target_work_id'::text) IS DISTINCT FROM (work_id)::text)) AND (NOT ((input_snapshot ->> 'target_step'::text) IS DISTINCT FROM step)) AND (step = ANY (ARRAY['sha256'::text, 'probe'::text, 'fingerprint'::text, 'metadata'::text])) AND (NOT (jsonb_typeof((input_snapshot -> 'rerun_target'::text)) IS DISTINCT FROM 'boolean'::text)) AND (NOT (jsonb_typeof((input_snapshot -> 'analysis_policy_version'::text)) IS DISTINCT FROM 'number'::text)) AND (((input_snapshot ->> 'analysis_policy_version'::text) ~ '^[1-9][0-9]*$'::text) IS TRUE)))),
    CONSTRAINT source_analysis_step_error_shape CHECK ((((state = 'failed'::text) AND (safe_error IS NOT NULL) AND (safe_error <> ''::text)) OR ((state <> 'failed'::text) AND (safe_error IS NULL)))),
    CONSTRAINT source_analysis_step_execution_all_or_none CHECK ((((execution_operation_id IS NULL) AND (execution_operation_attempt IS NULL) AND (execution_job_id IS NULL)) OR ((execution_operation_id IS NOT NULL) AND (execution_operation_attempt IS NOT NULL) AND (execution_operation_attempt > 0) AND (execution_job_id IS NOT NULL)))),
    CONSTRAINT source_analysis_step_result_matches_step CHECK ((((success_sha_variant_id IS NULL) OR (step = 'sha256'::text)) AND ((success_probe_variant_id IS NULL) OR (step = 'probe'::text)) AND ((success_fingerprint_result_id IS NULL) OR (step = 'fingerprint'::text)) AND ((success_metadata_result_id IS NULL) OR (step = 'metadata'::text)))),
    CONSTRAINT source_analysis_step_reuse_origin_shape CHECK (((state <> 'succeeded'::text) OR (success_reuse_origin IS NOT NULL))),
    CONSTRAINT source_analysis_step_skip_shape CHECK ((((state = 'skipped'::text) AND (skip_reason IS NOT NULL) AND (skip_reason <> ''::text)) OR ((state <> 'skipped'::text) AND (skip_reason IS NULL)))),
    CONSTRAINT source_analysis_step_state_check CHECK ((state = ANY (ARRAY['not_requested'::text, 'pending'::text, 'queued'::text, 'running'::text, 'succeeded'::text, 'failed'::text, 'skipped'::text]))),
    CONSTRAINT source_analysis_step_step_attempt_check CHECK ((step_attempt >= 0)),
    CONSTRAINT source_analysis_step_step_check CHECK ((step = ANY (ARRAY['sha256'::text, 'probe'::text, 'fingerprint'::text, 'metadata'::text]))),
    CONSTRAINT source_analysis_step_success_has_result CHECK (((state <> 'succeeded'::text) OR ((step = 'sha256'::text) AND (success_sha_variant_id IS NOT NULL)) OR ((step = 'probe'::text) AND (success_probe_variant_id IS NOT NULL)) OR ((step = 'fingerprint'::text) AND (success_fingerprint_result_id IS NOT NULL)) OR ((step = 'metadata'::text) AND (success_metadata_result_id IS NOT NULL)))),
    CONSTRAINT source_analysis_step_success_reuse_origin_check CHECK (((success_reuse_origin IS NULL) OR (success_reuse_origin = ANY (ARRAY['executed'::text, 'sha256'::text, 'work'::text]))))
);


--
-- Name: source_analysis_work; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_analysis_work (
    id uuid NOT NULL,
    location_id uuid NOT NULL,
    source_root_id uuid NOT NULL,
    configured_path text NOT NULL,
    inventory_path text NOT NULL,
    relative_path text NOT NULL,
    size_bytes bigint NOT NULL,
    mtime timestamp with time zone NOT NULL,
    sha256_enabled boolean NOT NULL,
    origin_scan_operation_id uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    current_location_id uuid,
    invalidated_at timestamp with time zone,
    CONSTRAINT source_analysis_work_current_location_origin_check CHECK (((current_location_id IS NULL) OR (current_location_id = location_id))),
    CONSTRAINT source_analysis_work_invalidated_detached CHECK (((invalidated_at IS NULL) OR (current_location_id IS NULL))),
    CONSTRAINT source_analysis_work_relative_path_check CHECK ((relative_path <> ''::text)),
    CONSTRAINT source_analysis_work_size_bytes_check CHECK ((size_bytes >= 0))
);


--
-- Name: source_analysis_work_artifact_binding; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_analysis_work_artifact_binding (
    work_id uuid NOT NULL,
    artifact_id uuid NOT NULL,
    borrower_operation_id uuid,
    borrower_operation_attempt integer,
    borrower_job_id bigint,
    requested_steps text[] DEFAULT '{}'::text[] NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT source_analysis_work_artifact_binding_borrower_shape CHECK ((((borrower_operation_id IS NULL) AND (borrower_operation_attempt IS NULL) AND (borrower_job_id IS NULL)) OR ((borrower_operation_id IS NOT NULL) AND (borrower_operation_attempt IS NOT NULL) AND (borrower_operation_attempt > 0) AND (borrower_job_id IS NOT NULL) AND (borrower_job_id > 0)))),
    CONSTRAINT source_analysis_work_artifact_binding_requested_steps CHECK ((requested_steps <@ ARRAY['sha256'::text, 'probe'::text, 'fingerprint'::text, 'metadata'::text]))
);


--
-- Name: source_analysis_work_execution; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_analysis_work_execution (
    work_id uuid NOT NULL,
    operation_id uuid NOT NULL,
    operation_attempt integer NOT NULL,
    job_id bigint NOT NULL,
    processing_mode text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT source_analysis_work_execution_job_id_check CHECK ((job_id > 0)),
    CONSTRAINT source_analysis_work_execution_operation_attempt_check CHECK ((operation_attempt > 0)),
    CONSTRAINT source_analysis_work_execution_processing_mode_check CHECK ((processing_mode = ANY (ARRAY['in_place'::text, 'staged'::text])))
);


--
-- Name: source_cleanup_completion; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_cleanup_completion (
    work_id uuid NOT NULL,
    source_root_id uuid NOT NULL,
    source_location_id uuid NOT NULL,
    media_variant_id uuid NOT NULL,
    configured_path text NOT NULL,
    inventory_path text NOT NULL,
    relative_path text NOT NULL,
    size_bytes bigint NOT NULL,
    mtime timestamp with time zone NOT NULL,
    kind text NOT NULL,
    handled_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT source_cleanup_completion_kind_check CHECK ((kind = ANY (ARRAY['native_removed'::text, 'absent_after_explicit_retry'::text]))),
    CONSTRAINT source_cleanup_completion_size_bytes_check CHECK ((size_bytes >= 0))
);


--
-- Name: TABLE source_cleanup_completion; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.source_cleanup_completion IS 'Current root-owned namespace exclusion, retained until an accepted observation of its relative path; snapshot identities do not assert live work.';


--
-- Name: source_cleanup_explicit_retry; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_cleanup_explicit_retry (
    id uuid NOT NULL,
    recovery_operation_id uuid NOT NULL,
    original_operation_id uuid NOT NULL,
    original_application_attempt integer CONSTRAINT source_cleanup_explicit_ret_original_application_attem_not_null NOT NULL,
    original_river_job_id bigint NOT NULL,
    original_claim_uuid uuid NOT NULL,
    position_id uuid NOT NULL,
    epoch uuid NOT NULL,
    publication_generation uuid NOT NULL,
    binding jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    consumed_application_attempt integer,
    consumed_river_job_id bigint,
    consumed_claim_uuid uuid,
    frontier_revision uuid,
    CONSTRAINT source_cleanup_explicit_retry_binding_contract CHECK ((public.valid_source_cleanup_explicit_retry_binding(binding, original_operation_id, original_application_attempt, original_river_job_id, original_claim_uuid, position_id, epoch, publication_generation) IS TRUE)),
    CONSTRAINT source_cleanup_explicit_retry_consumption_complete CHECK ((((consumed_application_attempt IS NULL) AND (consumed_river_job_id IS NULL) AND (consumed_claim_uuid IS NULL)) OR ((consumed_application_attempt IS NOT NULL) AND (consumed_river_job_id IS NOT NULL) AND (consumed_claim_uuid IS NOT NULL) AND (consumed_application_attempt > 0) AND (consumed_river_job_id > 0))))
);


--
-- Name: source_cleanup_explicit_retry_item; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_cleanup_explicit_retry_item (
    retry_id uuid NOT NULL,
    original_operation_id uuid CONSTRAINT source_cleanup_explicit_retry_it_original_operation_id_not_null NOT NULL,
    item_id uuid NOT NULL,
    owner_uuid uuid NOT NULL
);


--
-- Name: source_cleanup_explicit_retry_resolution; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_cleanup_explicit_retry_resolution (
    retry_id uuid NOT NULL,
    item_id uuid NOT NULL,
    recovery_operation_id uuid CONSTRAINT source_cleanup_explicit_retry_re_recovery_operation_id_not_null NOT NULL,
    application_attempt integer CONSTRAINT source_cleanup_explicit_retry_reso_application_attempt_not_null NOT NULL,
    river_job_id bigint NOT NULL,
    claim_uuid uuid NOT NULL,
    started_at timestamp with time zone NOT NULL,
    completed_at timestamp with time zone,
    resolution_kind text,
    no_mutation_at timestamp with time zone,
    CONSTRAINT source_cleanup_explicit_retry_resolut_application_attempt_check CHECK ((application_attempt > 0)),
    CONSTRAINT source_cleanup_explicit_retry_resolution_claim_uuid_check CHECK ((claim_uuid <> '00000000-0000-0000-0000-000000000000'::uuid)),
    CONSTRAINT source_cleanup_explicit_retry_resolution_resolution_kind_check CHECK ((resolution_kind = ANY (ARRAY['native_removed'::text, 'absent_after_explicit_retry'::text, 'original_native_completed'::text]))),
    CONSTRAINT source_cleanup_explicit_retry_resolution_river_job_id_check CHECK ((river_job_id > 0)),
    CONSTRAINT source_cleanup_retry_resolution_completion_shape CHECK (((((completed_at IS NULL) AND (resolution_kind IS NULL)) OR ((completed_at IS NOT NULL) AND (completed_at >= started_at) AND (resolution_kind IS NOT NULL))) IS TRUE)),
    CONSTRAINT source_cleanup_retry_resolution_no_mutation_shape CHECK (((no_mutation_at IS NULL) OR (isfinite(no_mutation_at) AND (no_mutation_at >= started_at) AND (completed_at IS NULL) AND (resolution_kind IS NULL))))
);


--
-- Name: source_cleanup_frontier_transfer_proof; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_cleanup_frontier_transfer_proof (
    transaction_id bigint NOT NULL,
    original_operation_id uuid CONSTRAINT source_cleanup_frontier_transfer_original_operation_id_not_null NOT NULL,
    recovery_operation_id uuid CONSTRAINT source_cleanup_frontier_transfer_recovery_operation_id_not_null NOT NULL,
    proof jsonb NOT NULL,
    CONSTRAINT source_cleanup_frontier_transfer_proof_proof_check CHECK (((jsonb_typeof(proof) = 'object'::text) AND (proof <> '{}'::jsonb)))
);


--
-- Name: source_cleanup_item; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_cleanup_item (
    id uuid NOT NULL,
    operation_id uuid NOT NULL,
    position_id uuid NOT NULL,
    epoch uuid NOT NULL,
    publication_generation uuid NOT NULL,
    state text NOT NULL,
    source_snapshot jsonb,
    borrower_revision uuid,
    mutation_claim_uuid uuid,
    mutation_started_at timestamp with time zone,
    mutation_completed_at timestamp with time zone,
    safe_error text,
    CONSTRAINT source_cleanup_item_live_borrower_check CHECK (((state <> ALL (ARRAY['queued'::text, 'claimed'::text, 'recovery_required'::text, 'retry_pending'::text])) OR ((source_snapshot IS NOT NULL) AND (jsonb_typeof(source_snapshot) = 'object'::text) AND (borrower_revision IS NOT NULL)))),
    CONSTRAINT source_cleanup_item_mutation_completion_check CHECK (((mutation_completed_at IS NULL) OR ((mutation_started_at IS NOT NULL) AND (mutation_completed_at >= mutation_started_at)))),
    CONSTRAINT source_cleanup_item_mutation_frontier_check CHECK ((((mutation_claim_uuid IS NULL) AND (mutation_started_at IS NULL)) OR ((mutation_claim_uuid IS NOT NULL) AND (mutation_started_at IS NOT NULL)))),
    CONSTRAINT source_cleanup_item_snapshot_object_check CHECK (((source_snapshot IS NULL) OR (jsonb_typeof(source_snapshot) = 'object'::text))),
    CONSTRAINT source_cleanup_item_state_check CHECK ((state = ANY (ARRAY['queued'::text, 'claimed'::text, 'recovery_required'::text, 'retry_pending'::text, 'cancelled'::text, 'stale'::text])))
);


--
-- Name: source_cleanup_owner; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_cleanup_owner (
    item_id uuid NOT NULL,
    operation_id uuid NOT NULL,
    application_attempt integer NOT NULL,
    river_job_id bigint NOT NULL,
    owner_uuid uuid NOT NULL,
    source_root_id uuid NOT NULL,
    source_location_id uuid NOT NULL,
    work_id uuid NOT NULL,
    CONSTRAINT source_cleanup_owner_application_attempt_check CHECK ((application_attempt > 0)),
    CONSTRAINT source_cleanup_owner_river_job_id_check CHECK ((river_job_id > 0))
);


--
-- Name: source_cleanup_recovery_item; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_cleanup_recovery_item (
    original_operation_id uuid NOT NULL,
    item_id uuid NOT NULL,
    kind text NOT NULL,
    started_at timestamp with time zone,
    completed_at timestamp with time zone,
    CONSTRAINT source_cleanup_recovery_item_kind_check CHECK ((kind = ANY (ARRAY['never_started'::text, 'uncertain'::text, 'native_removed'::text, 'absent_after_explicit_retry'::text, 'original_native_completed'::text]))),
    CONSTRAINT source_cleanup_recovery_item_shape CHECK (((((kind = 'never_started'::text) AND (started_at IS NULL) AND (completed_at IS NULL)) OR ((kind = 'uncertain'::text) AND (started_at IS NOT NULL) AND (completed_at IS NULL)) OR ((kind = ANY (ARRAY['native_removed'::text, 'absent_after_explicit_retry'::text, 'original_native_completed'::text])) AND (started_at IS NOT NULL) AND (completed_at IS NOT NULL) AND (completed_at >= started_at))) IS TRUE))
);


--
-- Name: source_cleanup_recovery_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_cleanup_recovery_state (
    original_operation_id uuid NOT NULL,
    revision uuid NOT NULL,
    returned_recovery_operation_id uuid CONSTRAINT source_cleanup_recovery_sta_returned_recovery_operatio_not_null NOT NULL,
    returned_application_attempt integer CONSTRAINT source_cleanup_recovery_sta_returned_application_attem_not_null NOT NULL,
    returned_river_job_id bigint NOT NULL,
    returned_river_attempt integer NOT NULL,
    returned_claim_uuid uuid NOT NULL,
    returned_boot_uuid uuid NOT NULL,
    returned_delivery_token text NOT NULL,
    proof jsonb NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT source_cleanup_recovery_stat_returned_application_attempt_check CHECK ((returned_application_attempt > 0)),
    CONSTRAINT source_cleanup_recovery_state_proof_check CHECK (((jsonb_typeof(proof) = 'object'::text) AND (proof <> '{}'::jsonb))),
    CONSTRAINT source_cleanup_recovery_state_returned_boot_uuid_check CHECK ((returned_boot_uuid <> '00000000-0000-0000-0000-000000000000'::uuid)),
    CONSTRAINT source_cleanup_recovery_state_returned_claim_uuid_check CHECK ((returned_claim_uuid <> '00000000-0000-0000-0000-000000000000'::uuid)),
    CONSTRAINT source_cleanup_recovery_state_returned_delivery_token_check CHECK ((returned_delivery_token <> ''::text)),
    CONSTRAINT source_cleanup_recovery_state_returned_river_attempt_check CHECK ((returned_river_attempt > 0)),
    CONSTRAINT source_cleanup_recovery_state_returned_river_job_id_check CHECK ((returned_river_job_id > 0))
);


--
-- Name: source_cleanup_root_abandonment; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_cleanup_root_abandonment (
    original_operation_id uuid NOT NULL,
    root_id uuid NOT NULL,
    transaction_id xid8 DEFAULT pg_current_xact_id() NOT NULL,
    confirmed_path text NOT NULL,
    confirmed_location_count bigint CONSTRAINT source_cleanup_root_abandonme_confirmed_location_count_not_null NOT NULL,
    evidence jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT transaction_timestamp() NOT NULL,
    CONSTRAINT source_cleanup_root_abandonment_confirmed_location_count_check CHECK ((confirmed_location_count >= 0)),
    CONSTRAINT source_cleanup_root_abandonment_confirmed_path_check CHECK ((btrim(confirmed_path) <> ''::text)),
    CONSTRAINT source_cleanup_root_abandonment_evidence_check CHECK ((jsonb_typeof(evidence) = 'object'::text))
);


--
-- Name: source_location; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_location (
    id uuid NOT NULL,
    source_root_id uuid NOT NULL,
    relative_path text NOT NULL,
    size_bytes bigint NOT NULL,
    mtime timestamp with time zone NOT NULL,
    last_seen_scan_generation bigint NOT NULL,
    probe_status text NOT NULL,
    safe_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    media_variant_id uuid,
    CONSTRAINT source_location_generation_positive CHECK ((last_seen_scan_generation > 0)),
    CONSTRAINT source_location_probe_error_has_error CHECK (((probe_status <> 'probe_error'::text) OR (safe_error IS NOT NULL))),
    CONSTRAINT source_location_probe_status_allowed CHECK ((probe_status = ANY (ARRAY['not_analyzed'::text, 'audio'::text, 'no_audio'::text, 'probe_error'::text]))),
    CONSTRAINT source_location_probe_status_has_no_error CHECK (((probe_status = 'probe_error'::text) OR (safe_error IS NULL))),
    CONSTRAINT source_location_relative_path_not_empty CHECK ((relative_path <> ''::text)),
    CONSTRAINT source_location_size_not_negative CHECK ((size_bytes >= 0))
);


--
-- Name: source_root; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_root (
    id uuid NOT NULL,
    configured_path text NOT NULL,
    display_name text NOT NULL,
    scan_generation bigint DEFAULT 0 NOT NULL,
    inventory_path text,
    last_successful_scan_at timestamp with time zone,
    last_applied_operation_id uuid,
    status text DEFAULT 'unknown'::text NOT NULL,
    safe_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    processing_mode text NOT NULL,
    CONSTRAINT source_root_display_name_not_empty CHECK ((display_name <> ''::text)),
    CONSTRAINT source_root_inventory_path_matches_generation CHECK (((inventory_path IS NULL) OR (scan_generation > 0))),
    CONSTRAINT source_root_processing_mode_check CHECK ((processing_mode = ANY (ARRAY['in_place'::text, 'staged'::text]))),
    CONSTRAINT source_root_scan_generation_not_negative CHECK ((scan_generation >= 0)),
    CONSTRAINT source_root_status_allowed CHECK ((status = ANY (ARRAY['unknown'::text, 'available'::text, 'unavailable'::text]))),
    CONSTRAINT source_root_unavailable_has_error CHECK (((status <> 'unavailable'::text) OR (safe_error IS NOT NULL)))
);


--
-- Name: source_scan_candidate; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_scan_candidate (
    id uuid NOT NULL,
    operation_id uuid NOT NULL,
    relative_path text NOT NULL,
    size_bytes bigint NOT NULL,
    mtime timestamp with time zone NOT NULL,
    probe_status text NOT NULL,
    safe_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    source_sha256 bytea,
    sha256_calculated_at timestamp with time zone,
    sha256_applied_operation_id uuid,
    audio_stream_count integer,
    ffprobe_version text,
    ffprobe_json jsonb,
    analysis_policy_version integer,
    observed_tags jsonb,
    inspected_at timestamp with time zone,
    probe_applied_operation_id uuid,
    prepared_analysis jsonb,
    CONSTRAINT source_scan_candidate_probe_error_has_error CHECK (((probe_status <> 'probe_error'::text) OR (safe_error IS NOT NULL))),
    CONSTRAINT source_scan_candidate_probe_group_all_or_none CHECK ((((ffprobe_version IS NULL) AND (ffprobe_json IS NULL) AND (analysis_policy_version IS NULL) AND (observed_tags IS NULL) AND (inspected_at IS NULL) AND (probe_applied_operation_id IS NULL)) OR ((ffprobe_version IS NOT NULL) AND (ffprobe_json IS NOT NULL) AND (analysis_policy_version IS NOT NULL) AND (analysis_policy_version >= 1) AND (observed_tags IS NOT NULL) AND (inspected_at IS NOT NULL) AND (probe_applied_operation_id IS NOT NULL)))),
    CONSTRAINT source_scan_candidate_probe_status_allowed CHECK ((probe_status = ANY (ARRAY['not_analyzed'::text, 'audio'::text, 'no_audio'::text, 'probe_error'::text]))),
    CONSTRAINT source_scan_candidate_probe_status_has_no_error CHECK (((probe_status = 'probe_error'::text) OR (safe_error IS NULL))),
    CONSTRAINT source_scan_candidate_relative_path_not_empty CHECK ((relative_path <> ''::text)),
    CONSTRAINT source_scan_candidate_sha256_length CHECK (((source_sha256 IS NULL) OR (octet_length(source_sha256) = 32))),
    CONSTRAINT source_scan_candidate_sha256_provenance CHECK ((((source_sha256 IS NULL) AND (sha256_calculated_at IS NULL) AND (sha256_applied_operation_id IS NULL)) OR ((source_sha256 IS NOT NULL) AND (sha256_calculated_at IS NOT NULL) AND (sha256_applied_operation_id IS NOT NULL)))),
    CONSTRAINT source_scan_candidate_size_not_negative CHECK ((size_bytes >= 0))
);


--
-- Name: source_work_variant_identity; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_work_variant_identity (
    work_id uuid NOT NULL,
    media_variant_id uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: tool_installation; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.tool_installation (
    id uuid NOT NULL,
    package_kind text NOT NULL,
    platform_goos text NOT NULL,
    platform_goarch text NOT NULL,
    source_name text NOT NULL,
    release_identity text NOT NULL,
    relative_path text NOT NULL,
    state text NOT NULL,
    executable_verification_output jsonb DEFAULT '{}'::jsonb CONSTRAINT tool_installation_executable_versions_not_null NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    verified_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    artifact_identities jsonb DEFAULT '{}'::jsonb NOT NULL,
    version text,
    CONSTRAINT tool_installation_package_kind_check CHECK ((package_kind = ANY (ARRAY['ffmpeg'::text, 'fpcalc'::text]))),
    CONSTRAINT tool_installation_ready_is_verified CHECK (((state <> 'ready'::text) OR (verified_at IS NOT NULL))),
    CONSTRAINT tool_installation_ready_version_check CHECK (((state <> 'ready'::text) OR ((version IS NOT NULL) AND (version <> ''::text)))),
    CONSTRAINT tool_installation_relative_path_matches_identity CHECK (((package_kind = ANY (ARRAY['ffmpeg'::text, 'fpcalc'::text])) AND (release_identity <> ''::text) AND (release_identity <> ALL (ARRAY['.'::text, '..'::text])) AND (release_identity !~ '[/\\:]'::text) AND (relative_path = ((package_kind ||
CASE
    WHEN (platform_goos = 'windows'::text) THEN chr(92)
    ELSE '/'::text
END) || release_identity)))),
    CONSTRAINT tool_installation_relative_path_not_empty CHECK ((relative_path <> ''::text)),
    CONSTRAINT tool_installation_release_identity_not_empty CHECK ((release_identity <> ''::text)),
    CONSTRAINT tool_installation_state_check CHECK ((state = ANY (ARRAY['preparing'::text, 'ready'::text, 'failed'::text])))
);


--
-- Name: tools_execution_claim; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.tools_execution_claim (
    operation_id uuid NOT NULL,
    attempt integer NOT NULL,
    river_job_id bigint NOT NULL,
    borrower text NOT NULL,
    claimed_at timestamp with time zone DEFAULT now() NOT NULL,
    borrowed boolean DEFAULT false NOT NULL,
    CONSTRAINT tools_execution_claim_attempt_check CHECK ((attempt > 0)),
    CONSTRAINT tools_execution_claim_borrower_check CHECK ((borrower = ANY (ARRAY['install'::text, 'move_tools_root'::text])))
);


--
-- Name: track_artist; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.track_artist (
    track_id uuid NOT NULL,
    "position" integer NOT NULL,
    artist_id uuid NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    name_join_phrase text DEFAULT ''::text NOT NULL,
    role text DEFAULT ''::text NOT NULL,
    CONSTRAINT track_artist_position_check CHECK (("position" >= 0))
);


--
-- Name: track_edition_revision; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.track_edition_revision (
    track_id uuid NOT NULL,
    revision bigint NOT NULL,
    last_writer xid8 DEFAULT pg_current_xact_id() NOT NULL,
    CONSTRAINT track_edition_revision_revision_check CHECK ((revision >= 1))
);


--
-- Name: track_publication; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.track_publication (
    position_id uuid NOT NULL,
    epoch uuid NOT NULL,
    generation uuid NOT NULL,
    relative_path text NOT NULL,
    ownership jsonb NOT NULL,
    actual_audio jsonb NOT NULL,
    actual_metadata jsonb NOT NULL,
    actual_assets jsonb NOT NULL,
    quality_policy_version integer NOT NULL,
    validated_at timestamp with time zone NOT NULL,
    initial_lyrics jsonb,
    cover_embedding jsonb,
    matching_confidence double precision,
    CONSTRAINT track_publication_actual_assets_object_check CHECK ((jsonb_typeof(actual_assets) = 'object'::text)),
    CONSTRAINT track_publication_actual_audio_object_check CHECK ((jsonb_typeof(actual_audio) = 'object'::text)),
    CONSTRAINT track_publication_actual_metadata_object_check CHECK ((jsonb_typeof(actual_metadata) = 'object'::text)),
    CONSTRAINT track_publication_cover_embedding_projection_check CHECK (((cover_embedding IS NULL) OR (((jsonb_typeof(cover_embedding) = 'object'::text) IS TRUE) AND ((cover_embedding ?& ARRAY['version'::text, 'generation'::text, 'receipt_operation_id'::text, 'receipt_release_id'::text, 'receipt_revision'::text, 'receipt_mode'::text, 'requested_generation'::text, 'requested_sha256'::text, 'outcome'::text, 'warning_code'::text]) IS TRUE) AND ((jsonb_typeof((cover_embedding -> 'version'::text)) = 'number'::text) IS TRUE) AND (((cover_embedding ->> 'version'::text) = ANY (ARRAY['1'::text, '2'::text])) IS TRUE) AND ((jsonb_typeof((cover_embedding -> 'generation'::text)) = 'string'::text) IS TRUE) AND (((cover_embedding ->> 'generation'::text) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text) IS TRUE) AND ((jsonb_typeof((cover_embedding -> 'receipt_operation_id'::text)) = 'string'::text) IS TRUE) AND (((cover_embedding ->> 'receipt_operation_id'::text) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text) IS TRUE) AND ((jsonb_typeof((cover_embedding -> 'receipt_release_id'::text)) = 'string'::text) IS TRUE) AND (((cover_embedding ->> 'receipt_release_id'::text) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text) IS TRUE) AND ((jsonb_typeof((cover_embedding -> 'receipt_revision'::text)) = 'number'::text) IS TRUE) AND (((cover_embedding ->> 'receipt_revision'::text) ~ '^[1-9][0-9]*$'::text) IS TRUE) AND ((jsonb_typeof((cover_embedding -> 'receipt_mode'::text)) = 'string'::text) IS TRUE) AND (((cover_embedding ->> 'receipt_mode'::text) = ANY (ARRAY['automatic'::text, 'manual'::text])) IS TRUE) AND ((jsonb_typeof((cover_embedding -> 'requested_generation'::text)) = 'string'::text) IS TRUE) AND (((cover_embedding ->> 'requested_generation'::text) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text) IS TRUE) AND ((jsonb_typeof((cover_embedding -> 'requested_sha256'::text)) = 'string'::text) IS TRUE) AND (((cover_embedding ->> 'requested_sha256'::text) ~ '^[0-9a-f]{64}$'::text) IS TRUE) AND ((jsonb_typeof((cover_embedding -> 'outcome'::text)) = 'string'::text) IS TRUE) AND ((jsonb_typeof((cover_embedding -> 'warning_code'::text)) = 'string'::text) IS TRUE) AND (((((cover_embedding ->> 'version'::text) = '1'::text) AND (NOT (cover_embedding ?| ARRAY['embedded_sha256'::text, 'embedded_mime'::text, 'embedded_size'::text])) AND ((cover_embedding ->> 'outcome'::text) = ANY (ARRAY['verified'::text, 'write_failed'::text, 'read_failed'::text, 'mismatch'::text]))) OR (((cover_embedding ->> 'version'::text) = '2'::text) AND ((((cover_embedding ->> 'outcome'::text) = 'verified'::text) AND ((cover_embedding ?& ARRAY['embedded_sha256'::text, 'embedded_mime'::text, 'embedded_size'::text]) IS TRUE) AND ((jsonb_typeof((cover_embedding -> 'embedded_sha256'::text)) = 'string'::text) IS TRUE) AND (((cover_embedding ->> 'embedded_sha256'::text) ~ '^[0-9a-f]{64}$'::text) IS TRUE) AND ((jsonb_typeof((cover_embedding -> 'embedded_mime'::text)) = 'string'::text) IS TRUE) AND (((cover_embedding ->> 'embedded_mime'::text) = 'image/png'::text) IS TRUE) AND ((jsonb_typeof((cover_embedding -> 'embedded_size'::text)) = 'number'::text) IS TRUE) AND (((cover_embedding ->> 'embedded_size'::text) ~ '^[1-9][0-9]*$'::text) IS TRUE)) OR (((cover_embedding ->> 'outcome'::text) <> 'verified'::text) AND (NOT (cover_embedding ?| ARRAY['embedded_sha256'::text, 'embedded_mime'::text, 'embedded_size'::text])) AND ((cover_embedding ->> 'outcome'::text) = ANY (ARRAY['write_failed'::text, 'read_failed'::text, 'mismatch'::text, 'preparation_failed'::text, 'absent_after_interruption'::text])))))) IS TRUE) AND (((((cover_embedding ->> 'outcome'::text) = 'verified'::text) AND ((cover_embedding ->> 'warning_code'::text) = ''::text)) OR (((cover_embedding ->> 'outcome'::text) = 'write_failed'::text) AND ((cover_embedding ->> 'warning_code'::text) = 'cover_write_failed'::text)) OR (((cover_embedding ->> 'outcome'::text) = 'read_failed'::text) AND ((cover_embedding ->> 'warning_code'::text) = 'cover_read_failed'::text)) OR (((cover_embedding ->> 'outcome'::text) = 'mismatch'::text) AND ((cover_embedding ->> 'warning_code'::text) = 'cover_mismatch'::text)) OR (((cover_embedding ->> 'version'::text) = '2'::text) AND ((cover_embedding ->> 'outcome'::text) = 'preparation_failed'::text) AND ((cover_embedding ->> 'warning_code'::text) = ANY (ARRAY['unsupported_source'::text, 'decode_failed'::text, 'derivative_failed'::text, 'source_unavailable'::text]))) OR (((cover_embedding ->> 'version'::text) = '2'::text) AND ((cover_embedding ->> 'outcome'::text) = 'absent_after_interruption'::text) AND ((cover_embedding ->> 'warning_code'::text) = 'cover_absent_after_interruption'::text))) IS TRUE)))),
    CONSTRAINT track_publication_initial_lyrics_object CHECK (((initial_lyrics IS NULL) OR (jsonb_typeof(initial_lyrics) = 'object'::text))),
    CONSTRAINT track_publication_matching_confidence_check CHECK (((matching_confidence IS NULL) OR ((matching_confidence >= (0)::double precision) AND (matching_confidence <= (1)::double precision)))),
    CONSTRAINT track_publication_ownership_object_check CHECK ((jsonb_typeof(ownership) = 'object'::text)),
    CONSTRAINT track_publication_quality_policy_version_check CHECK ((quality_policy_version > 0)),
    CONSTRAINT track_publication_relative_path_check CHECK ((relative_path <> ''::text))
);


--
-- Name: track_publication_attempt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.track_publication_attempt (
    operation_id uuid NOT NULL,
    position_id uuid NOT NULL,
    epoch uuid NOT NULL,
    expected_generation uuid,
    candidate_generation uuid NOT NULL,
    intent_kind text NOT NULL,
    phase text NOT NULL,
    frozen_inputs jsonb,
    namespace_manifest jsonb NOT NULL,
    resume_mode text DEFAULT 'prepare'::text NOT NULL,
    matching_confidence double precision,
    prepared_lyrics jsonb,
    prepared_candidate jsonb,
    current_first_scope jsonb,
    current_first_start jsonb,
    source_republish_start jsonb,
    manual_rewrite_start jsonb,
    execution_start jsonb,
    CONSTRAINT track_publication_attempt_current_first_scope_check CHECK (((current_first_scope IS NULL) OR ((jsonb_typeof(current_first_scope) = 'object'::text) AND (intent_kind = 'audio'::text) AND (expected_generation IS NULL)))),
    CONSTRAINT track_publication_attempt_current_first_start_check CHECK ((((current_first_start IS NULL) OR ((current_first_scope IS NOT NULL) AND (jsonb_typeof(current_first_start) = 'object'::text))) AND ((current_first_scope IS NULL) OR (prepared_candidate IS NULL) OR (current_first_start IS NOT NULL)))),
    CONSTRAINT track_publication_attempt_execution_start_check CHECK (((execution_start IS NULL) OR (jsonb_typeof(execution_start) = 'object'::text))),
    CONSTRAINT track_publication_attempt_frozen_inputs_phase_check CHECK (((frozen_inputs IS NOT NULL) AND (jsonb_typeof(frozen_inputs) = 'object'::text))),
    CONSTRAINT track_publication_attempt_intent_kind_check CHECK ((intent_kind = ANY (ARRAY['audio'::text, 'rewrite'::text, 'delete'::text, 'reorganize'::text]))),
    CONSTRAINT track_publication_attempt_manual_rewrite_start_check CHECK (((manual_rewrite_start IS NULL) OR ((jsonb_typeof(manual_rewrite_start) = 'object'::text) AND (intent_kind = 'rewrite'::text) AND (expected_generation IS NOT NULL) AND ((frozen_inputs ->> 'version'::text) = '1'::text) AND ((frozen_inputs ? 'manual_lyrics'::text) OR (frozen_inputs ? 'manual_cover'::text))))),
    CONSTRAINT track_publication_attempt_matching_confidence_check CHECK (((matching_confidence IS NULL) OR ((matching_confidence >= (0)::double precision) AND (matching_confidence <= (1)::double precision)))),
    CONSTRAINT track_publication_attempt_namespace_manifest_object_check CHECK ((jsonb_typeof(namespace_manifest) = 'object'::text)),
    CONSTRAINT track_publication_attempt_phase_check CHECK ((phase = ANY (ARRAY['queued'::text, 'preparing'::text, 'staged'::text, 'validated'::text, 'exposing'::text]))),
    CONSTRAINT track_publication_attempt_prepared_candidate_object CHECK (((prepared_candidate IS NULL) OR ((jsonb_typeof(prepared_candidate) = 'object'::text) AND (prepared_candidate ?& ARRAY['output_path'::text, 'directory_name'::text, 'file_name'::text, 'result'::text, 'inputs_digest'::text]) AND ((prepared_candidate - ARRAY['output_path'::text, 'directory_name'::text, 'file_name'::text, 'result'::text, 'inputs_digest'::text]) = '{}'::jsonb) AND (jsonb_typeof((prepared_candidate -> 'output_path'::text)) = 'string'::text) AND ((prepared_candidate ->> 'output_path'::text) <> ''::text) AND (jsonb_typeof((prepared_candidate -> 'directory_name'::text)) = 'string'::text) AND (jsonb_typeof((prepared_candidate -> 'file_name'::text)) = 'string'::text) AND (jsonb_typeof((prepared_candidate -> 'result'::text)) = 'object'::text) AND (jsonb_typeof((prepared_candidate -> 'inputs_digest'::text)) = 'string'::text) AND ((prepared_candidate ->> 'directory_name'::text) ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'::text) AND ((prepared_candidate ->> 'file_name'::text) <> ALL (ARRAY[''::text, '.'::text, '..'::text])) AND (length((prepared_candidate ->> 'file_name'::text)) <= 255) AND (POSITION(('/'::text) IN ((prepared_candidate ->> 'file_name'::text))) = 0) AND (POSITION((chr(92)) IN ((prepared_candidate ->> 'file_name'::text))) = 0) AND ((prepared_candidate ->> 'inputs_digest'::text) ~ '^[0-9a-f]{64}$'::text)))),
    CONSTRAINT track_publication_attempt_prepared_lyrics_object CHECK (((prepared_lyrics IS NULL) OR ((jsonb_typeof(prepared_lyrics) = 'object'::text) AND (prepared_lyrics ?& ARRAY['source'::text, 'lyrics'::text, 'sha256'::text, 'warning_code'::text]) AND (jsonb_typeof((prepared_lyrics -> 'source'::text)) = 'string'::text) AND (jsonb_typeof((prepared_lyrics -> 'lyrics'::text)) = 'string'::text) AND (jsonb_typeof((prepared_lyrics -> 'sha256'::text)) = 'string'::text) AND (jsonb_typeof((prepared_lyrics -> 'warning_code'::text)) = 'string'::text)))),
    CONSTRAINT track_publication_attempt_resume_mode_check CHECK ((resume_mode = ANY (ARRAY['prepare'::text, 'inspect_source_republish_target'::text]))),
    CONSTRAINT track_publication_attempt_source_republish_start_check CHECK (((source_republish_start IS NULL) OR ((jsonb_typeof(source_republish_start) = 'object'::text) AND (intent_kind = 'audio'::text) AND (expected_generation IS NOT NULL) AND ((frozen_inputs ->> 'version'::text) = '4'::text))))
);


--
-- Name: track_source; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.track_source (
    id uuid NOT NULL,
    track_id uuid NOT NULL,
    media_variant_id uuid NOT NULL,
    selected boolean DEFAULT false NOT NULL,
    compatible boolean DEFAULT true NOT NULL,
    decision_method text NOT NULL,
    policy_version text,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    source_metadata_result_id uuid,
    CONSTRAINT track_source_check CHECK ((((decision_method = 'manual'::text) AND (policy_version IS NULL)) OR ((decision_method = 'automatic'::text) AND (policy_version IS NOT NULL) AND (btrim(policy_version, U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000'::text) <> ''::text)))),
    CONSTRAINT track_source_decision_method_check CHECK ((decision_method = ANY (ARRAY['manual'::text, 'automatic'::text]))),
    CONSTRAINT track_source_metadata_check CHECK ((jsonb_typeof(metadata) = 'object'::text))
);


--
-- Name: matching_delivery id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_delivery ALTER COLUMN id SET DEFAULT nextval('public.matching_delivery_id_seq'::regclass);


--
-- Name: app_setting app_setting_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.app_setting
    ADD CONSTRAINT app_setting_pkey PRIMARY KEY (setting_name);


--
-- Name: artist_discography_checkpoint artist_discography_checkpoint_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.artist_discography_checkpoint
    ADD CONSTRAINT artist_discography_checkpoint_pkey PRIMARY KEY (owner_kind, owner_id);


--
-- Name: artist_search_revision artist_search_revision_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.artist_search_revision
    ADD CONSTRAINT artist_search_revision_pkey PRIMARY KEY (run_id);


--
-- Name: automatic_publication_outcome automatic_publication_outcome_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.automatic_publication_outcome
    ADD CONSTRAINT automatic_publication_outcome_pkey PRIMARY KEY (apply_operation_id, position_id);


--
-- Name: catalog_edge_revision catalog_edge_revision_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.catalog_edge_revision
    ADD CONSTRAINT catalog_edge_revision_pkey PRIMARY KEY (scope, owner_id);


--
-- Name: cover_art_archive_image cover_art_archive_image_original_identity_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.cover_art_archive_image
    ADD CONSTRAINT cover_art_archive_image_original_identity_key UNIQUE (release_mbid, image_id, original_mime);


--
-- Name: cover_art_archive_image cover_art_archive_image_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.cover_art_archive_image
    ADD CONSTRAINT cover_art_archive_image_pkey PRIMARY KEY (release_mbid, image_id);


--
-- Name: cover_art_archive_release cover_art_archive_release_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.cover_art_archive_release
    ADD CONSTRAINT cover_art_archive_release_pkey PRIMARY KEY (release_mbid);


--
-- Name: cover_art_archive_resume cover_art_archive_resume_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.cover_art_archive_resume
    ADD CONSTRAINT cover_art_archive_resume_pkey PRIMARY KEY (release_mbid, image_id, mime);


--
-- Name: cover_art_original_request_budget cover_art_original_request_budget_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.cover_art_original_request_budget
    ADD CONSTRAINT cover_art_original_request_budget_pkey PRIMARY KEY (release_mbid, original_id);


--
-- Name: cover_art_original_request_progress cover_art_original_request_progress_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.cover_art_original_request_progress
    ADD CONSTRAINT cover_art_original_request_progress_pkey PRIMARY KEY (release_mbid, original_id, mime, etag, total_size_bytes);


--
-- Name: cover_art_original_request_used_token cover_art_original_request_used_token_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.cover_art_original_request_used_token
    ADD CONSTRAINT cover_art_original_request_used_token_pkey PRIMARY KEY (release_mbid, original_id, token);


--
-- Name: genre_catalog genre_catalog_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.genre_catalog
    ADD CONSTRAINT genre_catalog_pkey PRIMARY KEY (singleton);


--
-- Name: incoming_group_matching_authority incoming_group_matching_authority_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_group_matching_authority
    ADD CONSTRAINT incoming_group_matching_authority_pkey PRIMARY KEY (group_id);


--
-- Name: incoming_group_member_location incoming_group_member_location_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_group_member_location
    ADD CONSTRAINT incoming_group_member_location_pkey PRIMARY KEY (group_id, variant_id, source_root_id, relative_path);


--
-- Name: incoming_group_member incoming_group_member_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_group_member
    ADD CONSTRAINT incoming_group_member_pkey PRIMARY KEY (group_id, variant_id);


--
-- Name: incoming_group_member incoming_group_member_variant_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_group_member
    ADD CONSTRAINT incoming_group_member_variant_id_key UNIQUE (variant_id);


--
-- Name: incoming_group incoming_group_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_group
    ADD CONSTRAINT incoming_group_pkey PRIMARY KEY (id);


--
-- Name: incoming_group_return_automatic_receipt incoming_group_return_automatic_receipt_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_group_return_automatic_receipt
    ADD CONSTRAINT incoming_group_return_automatic_receipt_pkey PRIMARY KEY (request_id);


--
-- Name: incoming_group_unlink_receipt incoming_group_unlink_receipt_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_group_unlink_receipt
    ADD CONSTRAINT incoming_group_unlink_receipt_pkey PRIMARY KEY (request_id);


--
-- Name: incoming_grouping_state incoming_grouping_state_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_grouping_state
    ADD CONSTRAINT incoming_grouping_state_pkey PRIMARY KEY (singleton);


--
-- Name: incoming_match_canonical_dependency incoming_match_canonical_dependency_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_match_canonical_dependency
    ADD CONSTRAINT incoming_match_canonical_dependency_pkey PRIMARY KEY (group_id, provider_source_id, configuration_identity, entity_kind, provider_key);


--
-- Name: incoming_match_evaluation incoming_match_evaluation_group_revision_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_match_evaluation
    ADD CONSTRAINT incoming_match_evaluation_group_revision_unique UNIQUE (group_id, evaluation_revision);


--
-- Name: incoming_match_evaluation_location incoming_match_evaluation_location_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_match_evaluation_location
    ADD CONSTRAINT incoming_match_evaluation_location_pkey PRIMARY KEY (group_id, file_member_id, source_root_id, relative_path);


--
-- Name: incoming_match_evaluation_member incoming_match_evaluation_member_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_match_evaluation_member
    ADD CONSTRAINT incoming_match_evaluation_member_pkey PRIMARY KEY (group_id, file_member_id);


--
-- Name: incoming_match_evaluation incoming_match_evaluation_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_match_evaluation
    ADD CONSTRAINT incoming_match_evaluation_pkey PRIMARY KEY (group_id);


--
-- Name: incoming_matching_automatic_admission incoming_matching_automatic_admission_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_matching_automatic_admission
    ADD CONSTRAINT incoming_matching_automatic_admission_pkey PRIMARY KEY (fingerprint);


--
-- Name: incoming_matching_generation incoming_matching_generation_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_matching_generation
    ADD CONSTRAINT incoming_matching_generation_pkey PRIMARY KEY (group_id);


--
-- Name: incoming_matching_reconcile_event incoming_matching_reconcile_event_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_matching_reconcile_event
    ADD CONSTRAINT incoming_matching_reconcile_event_pkey PRIMARY KEY (id);


--
-- Name: library_artist_photo library_artist_photo_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.library_artist_photo
    ADD CONSTRAINT library_artist_photo_pkey PRIMARY KEY (config_identity, artist_mbid);


--
-- Name: library_artwork_delivery library_artwork_delivery_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.library_artwork_delivery
    ADD CONSTRAINT library_artwork_delivery_pkey PRIMARY KEY (river_job_id);


--
-- Name: library_recording_search_result library_recording_search_result_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.library_recording_search_result
    ADD CONSTRAINT library_recording_search_result_pkey PRIMARY KEY (operation_id);


--
-- Name: local_artist local_artist_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.local_artist
    ADD CONSTRAINT local_artist_pkey PRIMARY KEY (id);


--
-- Name: local_matching_receipt local_matching_receipt_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.local_matching_receipt
    ADD CONSTRAINT local_matching_receipt_pkey PRIMARY KEY (request_id);


--
-- Name: local_recording local_recording_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.local_recording
    ADD CONSTRAINT local_recording_pkey PRIMARY KEY (id);


--
-- Name: local_release local_release_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.local_release
    ADD CONSTRAINT local_release_pkey PRIMARY KEY (id);


--
-- Name: local_track local_track_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.local_track
    ADD CONSTRAINT local_track_pkey PRIMARY KEY (id);


--
-- Name: manual_matching_admission manual_matching_admission_group_id_request_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_admission
    ADD CONSTRAINT manual_matching_admission_group_id_request_id_key UNIQUE (group_id, request_id);


--
-- Name: manual_matching_admission manual_matching_admission_lookup_operation_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_admission
    ADD CONSTRAINT manual_matching_admission_lookup_operation_id_key UNIQUE (lookup_operation_id);


--
-- Name: manual_matching_admission manual_matching_admission_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_admission
    ADD CONSTRAINT manual_matching_admission_pkey PRIMARY KEY (request_id);


--
-- Name: manual_matching_admission manual_matching_admission_run_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_admission
    ADD CONSTRAINT manual_matching_admission_run_id_key UNIQUE (run_id);


--
-- Name: manual_matching_lookup_seal manual_matching_lookup_seal_lookup_operation_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_lookup_seal
    ADD CONSTRAINT manual_matching_lookup_seal_lookup_operation_id_key UNIQUE (lookup_operation_id);


--
-- Name: manual_matching_lookup_seal manual_matching_lookup_seal_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_lookup_seal
    ADD CONSTRAINT manual_matching_lookup_seal_pkey PRIMARY KEY (request_id);


--
-- Name: manual_matching_receipt manual_matching_receipt_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_receipt
    ADD CONSTRAINT manual_matching_receipt_pkey PRIMARY KEY (request_id);


--
-- Name: manual_picker_search manual_picker_search_operation_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_picker_search
    ADD CONSTRAINT manual_picker_search_operation_id_key UNIQUE (operation_id);


--
-- Name: manual_picker_search manual_picker_search_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_picker_search
    ADD CONSTRAINT manual_picker_search_pkey PRIMARY KEY (request_id);


--
-- Name: manual_picker_search_result manual_picker_search_result_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_picker_search_result
    ADD CONSTRAINT manual_picker_search_result_pkey PRIMARY KEY (operation_id);


--
-- Name: manual_track_revision manual_track_revision_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_track_revision
    ADD CONSTRAINT manual_track_revision_pkey PRIMARY KEY (track_id);


--
-- Name: matching_acquisition_phase matching_acquisition_phase_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_acquisition_phase
    ADD CONSTRAINT matching_acquisition_phase_pkey PRIMARY KEY (run_id, revision);


--
-- Name: matching_acquisition matching_acquisition_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_acquisition
    ADD CONSTRAINT matching_acquisition_pkey PRIMARY KEY (run_id);


--
-- Name: matching_apply_receipt matching_apply_receipt_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_apply_receipt
    ADD CONSTRAINT matching_apply_receipt_pkey PRIMARY KEY (apply_operation_id);


--
-- Name: matching_apply_request matching_apply_request_apply_operation_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_apply_request
    ADD CONSTRAINT matching_apply_request_apply_operation_id_key UNIQUE (apply_operation_id);


--
-- Name: matching_apply_request matching_apply_request_group_id_evaluation_revision_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_apply_request
    ADD CONSTRAINT matching_apply_request_group_id_evaluation_revision_key UNIQUE (group_id, evaluation_revision);


--
-- Name: matching_delivery matching_delivery_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_delivery
    ADD CONSTRAINT matching_delivery_pkey PRIMARY KEY (id);


--
-- Name: matching_delivery matching_delivery_river_job_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_delivery
    ADD CONSTRAINT matching_delivery_river_job_id_key UNIQUE (river_job_id);


--
-- Name: matching_delivery matching_delivery_run_id_river_job_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_delivery
    ADD CONSTRAINT matching_delivery_run_id_river_job_id_key UNIQUE (run_id, river_job_id);


--
-- Name: matching_fallback_request_registration matching_fallback_request_registration_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_request_registration
    ADD CONSTRAINT matching_fallback_request_registration_pkey PRIMARY KEY (run_id, stage_index, role, request_id);


--
-- Name: matching_fallback_request_registration matching_fallback_request_registration_request_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_request_registration
    ADD CONSTRAINT matching_fallback_request_registration_request_id_key UNIQUE (request_id);


--
-- Name: matching_fallback_search_receipt matching_fallback_search_receipt_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_search_receipt
    ADD CONSTRAINT matching_fallback_search_receipt_pkey PRIMARY KEY (run_id, request_id);


--
-- Name: matching_fallback_search_receipt matching_fallback_search_receipt_request_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_search_receipt
    ADD CONSTRAINT matching_fallback_search_receipt_request_id_key UNIQUE (request_id);


--
-- Name: matching_fallback_stage_fact matching_fallback_stage_fact_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_stage_fact
    ADD CONSTRAINT matching_fallback_stage_fact_pkey PRIMARY KEY (run_id, stage_index);


--
-- Name: matching_local_recheck_handoff matching_local_recheck_handoff_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck_handoff
    ADD CONSTRAINT matching_local_recheck_handoff_id_key UNIQUE (id);


--
-- Name: matching_local_recheck_handoff matching_local_recheck_handoff_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck_handoff
    ADD CONSTRAINT matching_local_recheck_handoff_pkey PRIMARY KEY (recheck_id);


--
-- Name: matching_local_recheck matching_local_recheck_local_apply_operation_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck
    ADD CONSTRAINT matching_local_recheck_local_apply_operation_key UNIQUE (local_apply_operation_id);


--
-- Name: matching_local_recheck matching_local_recheck_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck
    ADD CONSTRAINT matching_local_recheck_pkey PRIMARY KEY (id);


--
-- Name: matching_local_recheck_publication matching_local_recheck_publication_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck_publication
    ADD CONSTRAINT matching_local_recheck_publication_pkey PRIMARY KEY (operation_id);


--
-- Name: matching_local_recheck_source matching_local_recheck_source_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck_source
    ADD CONSTRAINT matching_local_recheck_source_pkey PRIMARY KEY (recheck_id, work_id);


--
-- Name: matching_local_recheck_source matching_local_recheck_source_source_location_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck_source
    ADD CONSTRAINT matching_local_recheck_source_source_location_id_key UNIQUE (source_location_id);


--
-- Name: matching_local_recheck_source matching_local_recheck_source_work_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck_source
    ADD CONSTRAINT matching_local_recheck_source_work_id_key UNIQUE (work_id);


--
-- Name: matching_provider_dependency matching_provider_dependency_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_provider_dependency
    ADD CONSTRAINT matching_provider_dependency_pkey PRIMARY KEY (parent_run_id, request_id);


--
-- Name: matching_run matching_run_operation_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_run
    ADD CONSTRAINT matching_run_operation_id_key UNIQUE (operation_id);


--
-- Name: matching_run matching_run_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_run
    ADD CONSTRAINT matching_run_pkey PRIMARY KEY (id);


--
-- Name: matching_run matching_run_plan_admission_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_run
    ADD CONSTRAINT matching_run_plan_admission_key_key UNIQUE (plan_admission_key);


--
-- Name: matching_run_retirement_authorization matching_run_retirement_authorization_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_run_retirement_authorization
    ADD CONSTRAINT matching_run_retirement_authorization_pkey PRIMARY KEY (run_id);


--
-- Name: matching_run_target matching_run_target_group_id_target_generation_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_run_target
    ADD CONSTRAINT matching_run_target_group_id_target_generation_key UNIQUE (group_id, target_generation);


--
-- Name: matching_run_target matching_run_target_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_run_target
    ADD CONSTRAINT matching_run_target_pkey PRIMARY KEY (run_id, group_id);


--
-- Name: media_fingerprint_result media_fingerprint_result_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_fingerprint_result
    ADD CONSTRAINT media_fingerprint_result_pkey PRIMARY KEY (id);


--
-- Name: media_fingerprint_result media_fingerprint_result_source_sha256_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_fingerprint_result
    ADD CONSTRAINT media_fingerprint_result_source_sha256_unique UNIQUE (source_sha256);


--
-- Name: media_metadata_result media_metadata_result_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_metadata_result
    ADD CONSTRAINT media_metadata_result_pkey PRIMARY KEY (id);


--
-- Name: media_probe_cache media_probe_cache_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_probe_cache
    ADD CONSTRAINT media_probe_cache_pkey PRIMARY KEY (source_sha256, ffprobe_version_sha256, analysis_policy_version);


--
-- Name: media_variant media_variant_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_variant
    ADD CONSTRAINT media_variant_pkey PRIMARY KEY (id);


--
-- Name: media_variant media_variant_source_sha256_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_variant
    ADD CONSTRAINT media_variant_source_sha256_unique UNIQUE (source_sha256);


--
-- Name: musicbrainz_accepted_alias musicbrainz_accepted_alias_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_accepted_alias
    ADD CONSTRAINT musicbrainz_accepted_alias_pkey PRIMARY KEY (provider_id, entity_kind, old_mbid);


--
-- Name: musicbrainz_binding_eligibility musicbrainz_binding_eligibili_provider_id_entity_kind_provi_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_binding_eligibility
    ADD CONSTRAINT musicbrainz_binding_eligibili_provider_id_entity_kind_provi_key UNIQUE (provider_id, entity_kind, provider_key, bindable);


--
-- Name: musicbrainz_binding_eligibility musicbrainz_binding_eligibility_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_binding_eligibility
    ADD CONSTRAINT musicbrainz_binding_eligibility_pkey PRIMARY KEY (provider_id, entity_kind, provider_key);


--
-- Name: musicbrainz_evidence_revision musicbrainz_evidence_revision_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_evidence_revision
    ADD CONSTRAINT musicbrainz_evidence_revision_pkey PRIMARY KEY (provider_source_id, entity_kind, provider_key);


--
-- Name: musicbrainz_graph_revision musicbrainz_graph_revision_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_graph_revision
    ADD CONSTRAINT musicbrainz_graph_revision_pkey PRIMARY KEY (provider_id, entity_kind, provider_key);


--
-- Name: musicbrainz_lookup_issue musicbrainz_lookup_issue_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_lookup_issue
    ADD CONSTRAINT musicbrainz_lookup_issue_pkey PRIMARY KEY (provider_source_id, configuration_identity, entity_kind, mbid);


--
-- Name: musicbrainz_manual_entity_receipt musicbrainz_manual_entity_receipt_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_manual_entity_receipt
    ADD CONSTRAINT musicbrainz_manual_entity_receipt_pkey PRIMARY KEY (preview_digest);


--
-- Name: musicbrainz_manual_release_receipt musicbrainz_manual_release_receipt_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_manual_release_receipt
    ADD CONSTRAINT musicbrainz_manual_release_receipt_pkey PRIMARY KEY (request_id);


--
-- Name: provider_release_track musicbrainz_track_registry_release_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release_track
    ADD CONSTRAINT musicbrainz_track_registry_release_key UNIQUE (provider_id, id, release_id);


--
-- Name: obsolete_publication_output_cleanup obsolete_publication_output_cleanup_claim_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.obsolete_publication_output_cleanup
    ADD CONSTRAINT obsolete_publication_output_cleanup_claim_unique UNIQUE (namespace_claim_id);


--
-- Name: obsolete_publication_output_cleanup obsolete_publication_output_cleanup_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.obsolete_publication_output_cleanup
    ADD CONSTRAINT obsolete_publication_output_cleanup_pkey PRIMARY KEY (operation_id);


--
-- Name: operation operation_active_tools_operations_exclusive; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation
    ADD CONSTRAINT operation_active_tools_operations_exclusive EXCLUDE USING gist (numrange(
CASE
    WHEN (kind = 'move_tools_root'::text) THEN NULL::numeric
    WHEN tools_read_required THEN (hashtextextended((id)::text, (0)::bigint))::numeric
    WHEN (target_installation_id IS NOT NULL) THEN (hashtextextended((target_installation_id)::text, (0)::bigint))::numeric
    ELSE (hashtextextended((input_snapshot ->> 'target_identity'::text), (0)::bigint))::numeric
END,
CASE
    WHEN (kind = 'move_tools_root'::text) THEN NULL::numeric
    WHEN tools_read_required THEN (hashtextextended((id)::text, (0)::bigint))::numeric
    WHEN (target_installation_id IS NOT NULL) THEN (hashtextextended((target_installation_id)::text, (0)::bigint))::numeric
    ELSE (hashtextextended((input_snapshot ->> 'target_identity'::text), (0)::bigint))::numeric
END,
CASE
    WHEN (kind = 'move_tools_root'::text) THEN '()'::text
    ELSE '[]'::text
END) WITH &&) WHERE (((state = ANY (ARRAY['queued'::text, 'running'::text])) AND ((kind = 'move_tools_root'::text) OR tools_read_required OR (target_installation_id IS NOT NULL) OR (COALESCE((input_snapshot ->> 'target_identity'::text), ''::text) <> ''::text))));


--
-- Name: operation_completion_receipt operation_completion_receipt_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation_completion_receipt
    ADD CONSTRAINT operation_completion_receipt_pkey PRIMARY KEY (operation_id);


--
-- Name: operation_delivery_diagnostic operation_delivery_diagnostic_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation_delivery_diagnostic
    ADD CONSTRAINT operation_delivery_diagnostic_pkey PRIMARY KEY (operation_id);


--
-- Name: operation operation_id_attempt_job_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation
    ADD CONSTRAINT operation_id_attempt_job_unique UNIQUE (id, attempt, river_job_id);


--
-- Name: operation operation_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation
    ADD CONSTRAINT operation_pkey PRIMARY KEY (id);


--
-- Name: operation operation_river_job_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation
    ADD CONSTRAINT operation_river_job_id_key UNIQUE (river_job_id);


--
-- Name: operation_source_work_hold operation_source_work_hold_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation_source_work_hold
    ADD CONSTRAINT operation_source_work_hold_pkey PRIMARY KEY (operation_id, work_id);


--
-- Name: operation_tool_read_hold operation_tool_read_hold_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation_tool_read_hold
    ADD CONSTRAINT operation_tool_read_hold_pkey PRIMARY KEY (operation_id, installation_id);


--
-- Name: output_reset_journal output_reset_journal_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.output_reset_journal
    ADD CONSTRAINT output_reset_journal_pkey PRIMARY KEY (token);


--
-- Name: position_source_authority position_source_authority_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.position_source_authority
    ADD CONSTRAINT position_source_authority_pkey PRIMARY KEY (position_id);


--
-- Name: provider_artist_card_delivery provider_artist_card_delivery_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_artist_card_delivery
    ADD CONSTRAINT provider_artist_card_delivery_pkey PRIMARY KEY (river_job_id);


--
-- Name: provider_artist_discography_lease provider_artist_discography_lease_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_artist_discography_lease
    ADD CONSTRAINT provider_artist_discography_lease_pkey PRIMARY KEY (provider_source_id, configuration_identity, artist_mbid);


--
-- Name: provider_artist_discography provider_artist_discography_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_artist_discography
    ADD CONSTRAINT provider_artist_discography_pkey PRIMARY KEY (provider_source_id, configuration_identity, artist_mbid);


--
-- Name: provider_artist provider_artist_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_artist
    ADD CONSTRAINT provider_artist_pkey PRIMARY KEY (id);


--
-- Name: provider_artist provider_artist_provider_id_id_binding_provider_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_artist
    ADD CONSTRAINT provider_artist_provider_id_id_binding_provider_key_key UNIQUE (provider_id, id, binding_provider_key);


--
-- Name: provider_artist provider_artist_provider_id_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_artist
    ADD CONSTRAINT provider_artist_provider_id_id_key UNIQUE (provider_id, id);


--
-- Name: provider_artist provider_artist_provider_id_provider_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_artist
    ADD CONSTRAINT provider_artist_provider_id_provider_key_key UNIQUE (provider_id, provider_key);


--
-- Name: provider provider_code_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider
    ADD CONSTRAINT provider_code_key UNIQUE (code);


--
-- Name: provider_local_artist provider_local_artist_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_artist
    ADD CONSTRAINT provider_local_artist_pkey PRIMARY KEY (provider_id, provider_artist_id);


--
-- Name: provider_local_artist provider_local_artist_provider_id_local_artist_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_artist
    ADD CONSTRAINT provider_local_artist_provider_id_local_artist_id_key UNIQUE (provider_id, local_artist_id);


--
-- Name: provider_local_recording provider_local_recording_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_recording
    ADD CONSTRAINT provider_local_recording_pkey PRIMARY KEY (provider_id, provider_recording_id);


--
-- Name: provider_local_recording provider_local_recording_provider_id_local_recording_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_recording
    ADD CONSTRAINT provider_local_recording_provider_id_local_recording_id_key UNIQUE (provider_id, local_recording_id);


--
-- Name: provider_local_release provider_local_release_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_release
    ADD CONSTRAINT provider_local_release_pkey PRIMARY KEY (provider_id, provider_release_id);


--
-- Name: provider_local_release provider_local_release_provider_id_local_release_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_release
    ADD CONSTRAINT provider_local_release_provider_id_local_release_id_key UNIQUE (provider_id, local_release_id);


--
-- Name: provider_local_track provider_local_track_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_track
    ADD CONSTRAINT provider_local_track_pkey PRIMARY KEY (provider_id, provider_track_id);


--
-- Name: provider_local_track provider_local_track_provider_id_local_track_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_track
    ADD CONSTRAINT provider_local_track_provider_id_local_track_id_key UNIQUE (provider_id, local_track_id);


--
-- Name: provider_musicbrainz_enrichment provider_musicbrainz_enrichment_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_musicbrainz_enrichment
    ADD CONSTRAINT provider_musicbrainz_enrichment_pkey PRIMARY KEY (provider_source_id, configuration_identity, predecessor_kind, predecessor_mbid);


--
-- Name: provider_musicbrainz_ttl_cooldown provider_musicbrainz_ttl_cooldown_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_musicbrainz_ttl_cooldown
    ADD CONSTRAINT provider_musicbrainz_ttl_cooldown_pkey PRIMARY KEY (provider_source_id, configuration_identity, operation_kind, provider_cache_key);


--
-- Name: provider provider_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider
    ADD CONSTRAINT provider_pkey PRIMARY KEY (id);


--
-- Name: provider_recording provider_recording_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_recording
    ADD CONSTRAINT provider_recording_pkey PRIMARY KEY (id);


--
-- Name: provider_recording provider_recording_provider_id_id_binding_provider_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_recording
    ADD CONSTRAINT provider_recording_provider_id_id_binding_provider_key_key UNIQUE (provider_id, id, binding_provider_key);


--
-- Name: provider_recording provider_recording_provider_id_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_recording
    ADD CONSTRAINT provider_recording_provider_id_id_key UNIQUE (provider_id, id);


--
-- Name: provider_recording provider_recording_provider_id_provider_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_recording
    ADD CONSTRAINT provider_recording_provider_id_provider_key_key UNIQUE (provider_id, provider_key);


--
-- Name: provider_release_artist_credit provider_release_artist_credit_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release_artist_credit
    ADD CONSTRAINT provider_release_artist_credit_pkey PRIMARY KEY (provider_id, release_id, "position");


--
-- Name: provider_release provider_release_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release
    ADD CONSTRAINT provider_release_pkey PRIMARY KEY (id);


--
-- Name: provider_release provider_release_provider_id_id_binding_provider_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release
    ADD CONSTRAINT provider_release_provider_id_id_binding_provider_key_key UNIQUE (provider_id, id, binding_provider_key);


--
-- Name: provider_release provider_release_provider_id_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release
    ADD CONSTRAINT provider_release_provider_id_id_key UNIQUE (provider_id, id);


--
-- Name: provider_release provider_release_provider_id_provider_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release
    ADD CONSTRAINT provider_release_provider_id_provider_key_key UNIQUE (provider_id, provider_key);


--
-- Name: provider_release_track provider_release_track_match_target; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release_track
    ADD CONSTRAINT provider_release_track_match_target UNIQUE (provider_id, release_id, id);


--
-- Name: provider_release_track provider_release_track_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release_track
    ADD CONSTRAINT provider_release_track_pkey PRIMARY KEY (id);


--
-- Name: provider_release_track provider_release_track_provider_id_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release_track
    ADD CONSTRAINT provider_release_track_provider_id_id_key UNIQUE (provider_id, id);


--
-- Name: provider_release_track provider_release_track_provider_id_release_id_medium_positi_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release_track
    ADD CONSTRAINT provider_release_track_provider_id_release_id_medium_positi_key UNIQUE (provider_id, release_id, medium, "position") DEFERRABLE INITIALLY DEFERRED;


--
-- Name: provider_response_cache provider_response_cache_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_response_cache
    ADD CONSTRAINT provider_response_cache_pkey PRIMARY KEY (provider_source_id, cache_key);


--
-- Name: provider_source_entity_change provider_source_entity_change_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source_entity_change
    ADD CONSTRAINT provider_source_entity_change_pkey PRIMARY KEY (provider_source_id, entity_kind, provider_key, content_revision);


--
-- Name: provider_source_entity provider_source_entity_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source_entity
    ADD CONSTRAINT provider_source_entity_pkey PRIMARY KEY (provider_source_id, entity_kind, provider_key);


--
-- Name: provider_source provider_source_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source
    ADD CONSTRAINT provider_source_pkey PRIMARY KEY (id);


--
-- Name: provider_source provider_source_provider_id_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source
    ADD CONSTRAINT provider_source_provider_id_id_key UNIQUE (provider_id, id);


--
-- Name: provider_source provider_source_provider_id_namespace_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source
    ADD CONSTRAINT provider_source_provider_id_namespace_key UNIQUE (provider_id, namespace);


--
-- Name: provider_source_release_artist_credit provider_source_release_artist_credit_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source_release_artist_credit
    ADD CONSTRAINT provider_source_release_artist_credit_pkey PRIMARY KEY (provider_source_id, release_id, "position");


--
-- Name: provider_source_release_track provider_source_release_track_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source_release_track
    ADD CONSTRAINT provider_source_release_track_pkey PRIMARY KEY (provider_source_id, track_id);


--
-- Name: publication_attempt_cover_input publication_attempt_cover_input_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_attempt_cover_input
    ADD CONSTRAINT publication_attempt_cover_input_pkey PRIMARY KEY (operation_id);


--
-- Name: publication_automatic_album_cover_demand publication_automatic_album_cover_demand_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album_cover_demand
    ADD CONSTRAINT publication_automatic_album_cover_demand_pkey PRIMARY KEY (apply_operation_id, album_delivery);


--
-- Name: publication_automatic_album publication_automatic_album_delivery_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album
    ADD CONSTRAINT publication_automatic_album_delivery_key UNIQUE (apply_operation_id, album_delivery);


--
-- Name: publication_automatic_album_legacy_position publication_automatic_album_legacy_position_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album_legacy_position
    ADD CONSTRAINT publication_automatic_album_legacy_position_pkey PRIMARY KEY (apply_operation_id, album_delivery, position_id);


--
-- Name: publication_automatic_album_lyrics_demand publication_automatic_album_lyrics_demand_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album_lyrics_demand
    ADD CONSTRAINT publication_automatic_album_lyrics_demand_pkey PRIMARY KEY (apply_operation_id, album_delivery, position_id);


--
-- Name: publication_automatic_album publication_automatic_album_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album
    ADD CONSTRAINT publication_automatic_album_pkey PRIMARY KEY (apply_operation_id);


--
-- Name: publication_automatic_album_position publication_automatic_album_position_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album_position
    ADD CONSTRAINT publication_automatic_album_position_pkey PRIMARY KEY (apply_operation_id, position_id);


--
-- Name: publication_cover_derivative publication_cover_derivative_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_cover_derivative
    ADD CONSTRAINT publication_cover_derivative_pkey PRIMARY KEY (original_sha256, transform_version);


--
-- Name: publication_execution_claim publication_execution_claim_claim_uuid_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_execution_claim
    ADD CONSTRAINT publication_execution_claim_claim_uuid_key UNIQUE (claim_uuid);


--
-- Name: publication_execution_claim publication_execution_claim_delivery_identity_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_execution_claim
    ADD CONSTRAINT publication_execution_claim_delivery_identity_key UNIQUE (operation_id, application_attempt, river_job_id, claim_uuid);


--
-- Name: publication_execution_claim publication_execution_claim_operation_claim_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_execution_claim
    ADD CONSTRAINT publication_execution_claim_operation_claim_key UNIQUE (operation_id, claim_uuid);


--
-- Name: publication_execution_claim publication_execution_claim_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_execution_claim
    ADD CONSTRAINT publication_execution_claim_pkey PRIMARY KEY (operation_id, application_attempt);


--
-- Name: publication_first_lyrics_result publication_first_lyrics_result_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_first_lyrics_result
    ADD CONSTRAINT publication_first_lyrics_result_pkey PRIMARY KEY (position_id);


--
-- Name: publication_lyrics_lookup publication_lyrics_lookup_lookup_key_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_lyrics_lookup
    ADD CONSTRAINT publication_lyrics_lookup_lookup_key_key UNIQUE (lookup_key);


--
-- Name: publication_lyrics_lookup publication_lyrics_lookup_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_lyrics_lookup
    ADD CONSTRAINT publication_lyrics_lookup_pkey PRIMARY KEY (id);


--
-- Name: publication_manual_lyrics_receipt publication_manual_lyrics_receipt_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_manual_lyrics_receipt
    ADD CONSTRAINT publication_manual_lyrics_receipt_pkey PRIMARY KEY (position_id);


--
-- Name: publication_namespace_claim publication_namespace_claim_cleanup_identity_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_namespace_claim
    ADD CONSTRAINT publication_namespace_claim_cleanup_identity_unique UNIQUE (id, epoch, owner_position_id, relative_path, node_kind);


--
-- Name: publication_namespace_claim publication_namespace_claim_key_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_namespace_claim
    ADD CONSTRAINT publication_namespace_claim_key_unique UNIQUE (epoch, key_digest);


--
-- Name: publication_namespace_claim publication_namespace_claim_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_namespace_claim
    ADD CONSTRAINT publication_namespace_claim_pkey PRIMARY KEY (id);


--
-- Name: publication_namespace_reservation publication_namespace_reservation_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_namespace_reservation
    ADD CONSTRAINT publication_namespace_reservation_pkey PRIMARY KEY (namespace_claim_id, position_id, generation);


--
-- Name: publication_namespace_state publication_namespace_state_output_epoch_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_namespace_state
    ADD CONSTRAINT publication_namespace_state_output_epoch_key UNIQUE (output_epoch);


--
-- Name: publication_namespace_state publication_namespace_state_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_namespace_state
    ADD CONSTRAINT publication_namespace_state_pkey PRIMARY KEY (singleton);


--
-- Name: publication_ordinary_install_permit publication_ordinary_install_permit_operation_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_ordinary_install_permit
    ADD CONSTRAINT publication_ordinary_install_permit_operation_id_key UNIQUE (operation_id);


--
-- Name: publication_ordinary_install_permit publication_ordinary_install_permit_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_ordinary_install_permit
    ADD CONSTRAINT publication_ordinary_install_permit_pkey PRIMARY KEY (token);


--
-- Name: publication_ordinary_install_permit publication_ordinary_install_permit_position_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_ordinary_install_permit
    ADD CONSTRAINT publication_ordinary_install_permit_position_id_key UNIQUE (position_id);


--
-- Name: publication_owner_revision publication_owner_revision_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_owner_revision
    ADD CONSTRAINT publication_owner_revision_pkey PRIMARY KEY (position_id);


--
-- Name: publication_prepared_install_permit publication_prepared_install_permit_operation_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_prepared_install_permit
    ADD CONSTRAINT publication_prepared_install_permit_operation_id_key UNIQUE (operation_id);


--
-- Name: publication_prepared_install_permit publication_prepared_install_permit_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_prepared_install_permit
    ADD CONSTRAINT publication_prepared_install_permit_pkey PRIMARY KEY (token);


--
-- Name: publication_prepared_install_permit publication_prepared_install_permit_position_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_prepared_install_permit
    ADD CONSTRAINT publication_prepared_install_permit_position_id_key UNIQUE (position_id);


--
-- Name: publication_reconciliation_dirty_scope publication_reconciliation_dirty_scope_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_reconciliation_dirty_scope
    ADD CONSTRAINT publication_reconciliation_dirty_scope_pkey PRIMARY KEY (output_epoch, position_id, scope);


--
-- Name: publication_reconciliation_request publication_reconciliation_request_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_reconciliation_request
    ADD CONSTRAINT publication_reconciliation_request_pkey PRIMARY KEY (output_epoch, position_id);


--
-- Name: publication_result_receipt publication_result_receipt_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_result_receipt
    ADD CONSTRAINT publication_result_receipt_pkey PRIMARY KEY (operation_id, application_attempt);


--
-- Name: publication_result_receipt publication_result_receipt_receipt_order_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_result_receipt
    ADD CONSTRAINT publication_result_receipt_receipt_order_key UNIQUE (receipt_order);


--
-- Name: publication_root_abandonment publication_root_abandonment_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_root_abandonment
    ADD CONSTRAINT publication_root_abandonment_pkey PRIMARY KEY (operation_id);


--
-- Name: publication_source_cleanup_hold_wait publication_source_cleanup_hold_wait_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_cleanup_hold_wait
    ADD CONSTRAINT publication_source_cleanup_hold_wait_pkey PRIMARY KEY (origin_id, hold_operation_id, source_location_id, work_id);


--
-- Name: publication_source_cleanup_request publication_source_cleanup_request_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_cleanup_request
    ADD CONSTRAINT publication_source_cleanup_request_pkey PRIMARY KEY (originating_operation_id);


--
-- Name: publication_source_cleanup_request publication_source_cleanup_request_position_epoch_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_cleanup_request
    ADD CONSTRAINT publication_source_cleanup_request_position_epoch_key UNIQUE (position_id, output_epoch);


--
-- Name: publication_source_hold publication_source_hold_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_hold
    ADD CONSTRAINT publication_source_hold_pkey PRIMARY KEY (operation_id);


--
-- Name: publication_source_hold publication_source_hold_uuid_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_hold
    ADD CONSTRAINT publication_source_hold_uuid_key UNIQUE (hold_uuid);


--
-- Name: publication_workspace publication_workspace_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_workspace
    ADD CONSTRAINT publication_workspace_pkey PRIMARY KEY (id);


--
-- Name: publication_workspace publication_workspace_root_path_relative_path_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_workspace
    ADD CONSTRAINT publication_workspace_root_path_relative_path_key UNIQUE (root_path, relative_path);


--
-- Name: recording_artist recording_artist_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.recording_artist
    ADD CONSTRAINT recording_artist_pkey PRIMARY KEY (recording_id, "position");


--
-- Name: release_artist release_artist_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_artist
    ADD CONSTRAINT release_artist_pkey PRIMARY KEY (release_id, "position");


--
-- Name: release_medium release_medium_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_medium
    ADD CONSTRAINT release_medium_pkey PRIMARY KEY (id);


--
-- Name: release_medium release_medium_release_id_medium_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_medium
    ADD CONSTRAINT release_medium_release_id_medium_key UNIQUE (release_id, medium);


--
-- Name: release_publication_cover release_publication_cover_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_publication_cover
    ADD CONSTRAINT release_publication_cover_pkey PRIMARY KEY (release_id);


--
-- Name: release_track release_track_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_track
    ADD CONSTRAINT release_track_id_key UNIQUE (id);


--
-- Name: release_track release_track_id_release_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_track
    ADD CONSTRAINT release_track_id_release_key UNIQUE (id, release_id);


--
-- Name: release_track release_track_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_track
    ADD CONSTRAINT release_track_pkey PRIMARY KEY (release_id, medium, "position");


--
-- Name: scan_pipeline_album scan_pipeline_album_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_album
    ADD CONSTRAINT scan_pipeline_album_pkey PRIMARY KEY (apply_operation_id);


--
-- Name: scan_pipeline_analysis scan_pipeline_analysis_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_analysis
    ADD CONSTRAINT scan_pipeline_analysis_pkey PRIMARY KEY (scan_operation_id, scan_attempt, work_id, step);


--
-- Name: scan_pipeline_folder scan_pipeline_folder_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_folder
    ADD CONSTRAINT scan_pipeline_folder_pkey PRIMARY KEY (scan_operation_id, scan_attempt, root_id, folder);


--
-- Name: scan_pipeline_match_admission scan_pipeline_match_admission_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_match_admission
    ADD CONSTRAINT scan_pipeline_match_admission_pkey PRIMARY KEY (group_id, generation);


--
-- Name: scan_pipeline_match_followup scan_pipeline_match_followup_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_match_followup
    ADD CONSTRAINT scan_pipeline_match_followup_pkey PRIMARY KEY (parent_run_id, group_id, generation);


--
-- Name: scan_pipeline_match_request scan_pipeline_match_request_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_match_request
    ADD CONSTRAINT scan_pipeline_match_request_pkey PRIMARY KEY (scan_operation_id, scan_attempt, group_id, generation);


--
-- Name: scan_pipeline_match_review scan_pipeline_match_review_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_match_review
    ADD CONSTRAINT scan_pipeline_match_review_pkey PRIMARY KEY (run_id, group_id);


--
-- Name: scan_pipeline_operation_end scan_pipeline_operation_end_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_operation_end
    ADD CONSTRAINT scan_pipeline_operation_end_pkey PRIMARY KEY (operation_id);


--
-- Name: scan_pipeline_publication scan_pipeline_publication_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_publication
    ADD CONSTRAINT scan_pipeline_publication_pkey PRIMARY KEY (parent_operation_id, operation_id);


--
-- Name: scan_pipeline_publication_request scan_pipeline_publication_request_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_publication_request
    ADD CONSTRAINT scan_pipeline_publication_request_pkey PRIMARY KEY (parent_operation_id, output_epoch, position_id, generation);


--
-- Name: scan_pipeline_recheck_completion scan_pipeline_recheck_completion_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_recheck_completion
    ADD CONSTRAINT scan_pipeline_recheck_completion_pkey PRIMARY KEY (parent_run_id);


--
-- Name: scan_pipeline_run scan_pipeline_run_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_run
    ADD CONSTRAINT scan_pipeline_run_pkey PRIMARY KEY (scan_operation_id, scan_attempt);


--
-- Name: source_analysis_artifact_cleanup_item source_analysis_artifact_cleanup_item_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_artifact_cleanup_item
    ADD CONSTRAINT source_analysis_artifact_cleanup_item_pkey PRIMARY KEY (artifact_id, operation_id, operation_attempt, job_id);


--
-- Name: source_analysis_artifact source_analysis_artifact_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_artifact
    ADD CONSTRAINT source_analysis_artifact_pkey PRIMARY KEY (id);


--
-- Name: source_analysis_artifact source_analysis_artifact_relative_output_path_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_artifact
    ADD CONSTRAINT source_analysis_artifact_relative_output_path_key UNIQUE (relative_output_path);


--
-- Name: source_analysis_artifact source_analysis_artifact_work_id_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_artifact
    ADD CONSTRAINT source_analysis_artifact_work_id_id_key UNIQUE (work_id, id);


--
-- Name: source_analysis_step source_analysis_step_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_step
    ADD CONSTRAINT source_analysis_step_pkey PRIMARY KEY (work_id, step);


--
-- Name: source_analysis_work_artifact_binding source_analysis_work_artifact_binding_artifact_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_work_artifact_binding
    ADD CONSTRAINT source_analysis_work_artifact_binding_artifact_id_key UNIQUE (artifact_id);


--
-- Name: source_analysis_work_artifact_binding source_analysis_work_artifact_binding_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_work_artifact_binding
    ADD CONSTRAINT source_analysis_work_artifact_binding_pkey PRIMARY KEY (work_id);


--
-- Name: source_analysis_work_execution source_analysis_work_execution_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_work_execution
    ADD CONSTRAINT source_analysis_work_execution_pkey PRIMARY KEY (work_id, operation_id, operation_attempt, job_id);


--
-- Name: source_analysis_work source_analysis_work_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_work
    ADD CONSTRAINT source_analysis_work_pkey PRIMARY KEY (id);


--
-- Name: source_cleanup_completion source_cleanup_completion_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_completion
    ADD CONSTRAINT source_cleanup_completion_pkey PRIMARY KEY (work_id);


--
-- Name: source_cleanup_explicit_retry_item source_cleanup_explicit_retry_item_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry_item
    ADD CONSTRAINT source_cleanup_explicit_retry_item_pkey PRIMARY KEY (retry_id, item_id);


--
-- Name: source_cleanup_explicit_retry source_cleanup_explicit_retry_one_outstanding; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry
    ADD CONSTRAINT source_cleanup_explicit_retry_one_outstanding UNIQUE (original_operation_id, original_claim_uuid);


--
-- Name: source_cleanup_explicit_retry source_cleanup_explicit_retry_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry
    ADD CONSTRAINT source_cleanup_explicit_retry_pkey PRIMARY KEY (id);


--
-- Name: source_cleanup_explicit_retry source_cleanup_explicit_retry_recovery_operation_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry
    ADD CONSTRAINT source_cleanup_explicit_retry_recovery_operation_id_key UNIQUE (recovery_operation_id);


--
-- Name: source_cleanup_explicit_retry_resolution source_cleanup_explicit_retry_resolution_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry_resolution
    ADD CONSTRAINT source_cleanup_explicit_retry_resolution_pkey PRIMARY KEY (retry_id, item_id);


--
-- Name: source_cleanup_frontier_transfer_proof source_cleanup_frontier_transfer_proof_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_frontier_transfer_proof
    ADD CONSTRAINT source_cleanup_frontier_transfer_proof_pkey PRIMARY KEY (transaction_id, original_operation_id, recovery_operation_id);


--
-- Name: source_cleanup_item source_cleanup_item_id_operation_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_item
    ADD CONSTRAINT source_cleanup_item_id_operation_key UNIQUE (id, operation_id);


--
-- Name: source_cleanup_item source_cleanup_item_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_item
    ADD CONSTRAINT source_cleanup_item_pkey PRIMARY KEY (id);


--
-- Name: source_cleanup_owner source_cleanup_owner_item_owner_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_owner
    ADD CONSTRAINT source_cleanup_owner_item_owner_key UNIQUE (item_id, owner_uuid);


--
-- Name: source_cleanup_owner source_cleanup_owner_owner_uuid_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_owner
    ADD CONSTRAINT source_cleanup_owner_owner_uuid_key UNIQUE (owner_uuid);


--
-- Name: source_cleanup_owner source_cleanup_owner_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_owner
    ADD CONSTRAINT source_cleanup_owner_pkey PRIMARY KEY (item_id);


--
-- Name: source_cleanup_owner source_cleanup_owner_source_location_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_owner
    ADD CONSTRAINT source_cleanup_owner_source_location_id_key UNIQUE (source_location_id);


--
-- Name: source_cleanup_owner source_cleanup_owner_work_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_owner
    ADD CONSTRAINT source_cleanup_owner_work_id_key UNIQUE (work_id);


--
-- Name: source_cleanup_recovery_item source_cleanup_recovery_item_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_recovery_item
    ADD CONSTRAINT source_cleanup_recovery_item_pkey PRIMARY KEY (original_operation_id, item_id);


--
-- Name: source_cleanup_recovery_state source_cleanup_recovery_state_original_operation_id_revisio_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_recovery_state
    ADD CONSTRAINT source_cleanup_recovery_state_original_operation_id_revisio_key UNIQUE (original_operation_id, revision);


--
-- Name: source_cleanup_recovery_state source_cleanup_recovery_state_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_recovery_state
    ADD CONSTRAINT source_cleanup_recovery_state_pkey PRIMARY KEY (original_operation_id);


--
-- Name: source_cleanup_root_abandonment source_cleanup_root_abandonment_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_root_abandonment
    ADD CONSTRAINT source_cleanup_root_abandonment_pkey PRIMARY KEY (original_operation_id);


--
-- Name: source_location source_location_id_root_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_location
    ADD CONSTRAINT source_location_id_root_unique UNIQUE (id, source_root_id);


--
-- Name: source_location source_location_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_location
    ADD CONSTRAINT source_location_pkey PRIMARY KEY (id);


--
-- Name: source_location source_location_root_path_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_location
    ADD CONSTRAINT source_location_root_path_unique UNIQUE (source_root_id, relative_path);


--
-- Name: source_root source_root_configured_path_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_root
    ADD CONSTRAINT source_root_configured_path_unique UNIQUE (configured_path);


--
-- Name: source_root source_root_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_root
    ADD CONSTRAINT source_root_pkey PRIMARY KEY (id);


--
-- Name: source_scan_candidate source_scan_candidate_operation_path_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_scan_candidate
    ADD CONSTRAINT source_scan_candidate_operation_path_unique UNIQUE (operation_id, relative_path);


--
-- Name: source_scan_candidate source_scan_candidate_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_scan_candidate
    ADD CONSTRAINT source_scan_candidate_pkey PRIMARY KEY (id);


--
-- Name: source_work_variant_identity source_work_variant_identity_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_work_variant_identity
    ADD CONSTRAINT source_work_variant_identity_pkey PRIMARY KEY (work_id);


--
-- Name: tool_installation tool_installation_identity_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tool_installation
    ADD CONSTRAINT tool_installation_identity_unique UNIQUE (package_kind, source_name, release_identity, platform_goos, platform_goarch);


--
-- Name: tool_installation tool_installation_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tool_installation
    ADD CONSTRAINT tool_installation_pkey PRIMARY KEY (id);


--
-- Name: tools_execution_claim tools_execution_claim_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tools_execution_claim
    ADD CONSTRAINT tools_execution_claim_pkey PRIMARY KEY (operation_id);


--
-- Name: track_artist track_artist_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_artist
    ADD CONSTRAINT track_artist_pkey PRIMARY KEY (track_id, "position");


--
-- Name: track_edition_revision track_edition_revision_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_edition_revision
    ADD CONSTRAINT track_edition_revision_pkey PRIMARY KEY (track_id);


--
-- Name: track_publication_attempt track_publication_attempt_operation_epoch_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_publication_attempt
    ADD CONSTRAINT track_publication_attempt_operation_epoch_unique UNIQUE (operation_id, epoch);


--
-- Name: track_publication_attempt track_publication_attempt_operation_position_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_publication_attempt
    ADD CONSTRAINT track_publication_attempt_operation_position_key UNIQUE (operation_id, position_id);


--
-- Name: track_publication_attempt track_publication_attempt_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_publication_attempt
    ADD CONSTRAINT track_publication_attempt_pkey PRIMARY KEY (operation_id);


--
-- Name: track_publication_attempt track_publication_attempt_position_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_publication_attempt
    ADD CONSTRAINT track_publication_attempt_position_key UNIQUE (position_id);


--
-- Name: track_publication track_publication_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_publication
    ADD CONSTRAINT track_publication_pkey PRIMARY KEY (position_id);


--
-- Name: track_source track_source_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_source
    ADD CONSTRAINT track_source_pkey PRIMARY KEY (id);


--
-- Name: track_source track_source_receipt_pin_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_source
    ADD CONSTRAINT track_source_receipt_pin_key UNIQUE (id, track_id, media_variant_id, compatible);


--
-- Name: track_source track_source_track_id_media_variant_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_source
    ADD CONSTRAINT track_source_track_id_media_variant_id_key UNIQUE (track_id, media_variant_id);


--
-- Name: artist_search_fingerprint; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX artist_search_fingerprint ON public.source_analysis_step USING btree (success_fingerprint_result_id) WHERE (success_fingerprint_result_id IS NOT NULL);


--
-- Name: artist_search_initial_owner; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX artist_search_initial_owner ON public.matching_acquisition USING btree (((((intent -> 'initial_provider_inputs'::text) -> 0) ->> 'operation_id'::text))) WHERE ((intent_version = 2) AND ((((intent -> 'initial_provider_inputs'::text) -> 0) ->> 'kind'::text) = 'provider_artist_search'::text));


--
-- Name: artist_search_location_root; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX artist_search_location_root ON public.incoming_group_member_location USING btree (source_root_id, group_id);


--
-- Name: artist_search_probe; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX artist_search_probe ON public.source_analysis_step USING btree (success_probe_variant_id) WHERE (success_probe_variant_id IS NOT NULL);


--
-- Name: artist_search_sha; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX artist_search_sha ON public.source_analysis_step USING btree (success_sha_variant_id) WHERE (success_sha_variant_id IS NOT NULL);


--
-- Name: automatic_publication_outcome_recent; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX automatic_publication_outcome_recent ON public.automatic_publication_outcome USING btree (output_epoch, (
CASE
    WHEN (state = 'blocked'::text) THEN 0
    WHEN (warning <> ''::text) THEN 1
    ELSE 2
END), recorded_at DESC, apply_operation_id, position_id);


--
-- Name: cover_art_archive_resume_updated_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX cover_art_archive_resume_updated_at_idx ON public.cover_art_archive_resume USING btree (updated_at);


--
-- Name: incoming_group_member_location_location_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX incoming_group_member_location_location_idx ON public.incoming_group_member_location USING btree (location_id, group_id);


--
-- Name: incoming_group_member_location_variant_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX incoming_group_member_location_variant_idx ON public.incoming_group_member_location USING btree (variant_id);


--
-- Name: incoming_group_member_location_work_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX incoming_group_member_location_work_idx ON public.incoming_group_member_location USING btree (work_id);


--
-- Name: incoming_group_return_automatic_receipt_group_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX incoming_group_return_automatic_receipt_group_idx ON public.incoming_group_return_automatic_receipt USING btree (group_id, created_at);


--
-- Name: incoming_match_canonical_dependency_reverse_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX incoming_match_canonical_dependency_reverse_idx ON public.incoming_match_canonical_dependency USING btree (provider_source_id, configuration_identity, entity_kind, provider_key, group_id);


--
-- Name: incoming_matching_reconcile_current_pending_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX incoming_matching_reconcile_current_pending_idx ON public.incoming_matching_reconcile_event USING btree (reason) WHERE ((reason = 'current'::text) AND (state = 'pending'::text));


--
-- Name: incoming_matching_reconcile_dispatched_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX incoming_matching_reconcile_dispatched_idx ON public.incoming_matching_reconcile_event USING btree (registered_job_id) WHERE (state = 'dispatched'::text);


--
-- Name: incoming_matching_reconcile_pending_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX incoming_matching_reconcile_pending_idx ON public.incoming_matching_reconcile_event USING btree (created_at, id) WHERE (state = 'pending'::text);


--
-- Name: incoming_matching_reconcile_source_unique; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX incoming_matching_reconcile_source_unique ON public.incoming_matching_reconcile_event USING btree (source_operation_id, source_attempt, reason) WHERE (reason = ANY (ARRAY['analysis_success'::text, 'scan_success'::text]));


--
-- Name: incoming_matching_reconcile_startup_open_unique; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX incoming_matching_reconcile_startup_open_unique ON public.incoming_matching_reconcile_event USING btree (reason) WHERE ((reason = 'startup'::text) AND (state = ANY (ARRAY['pending'::text, 'dispatched'::text])));


--
-- Name: library_artwork_edition_recovery_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX library_artwork_edition_recovery_idx ON public.library_artwork_delivery USING btree (((job_args ->> 'release_mbid'::text)), river_job_id DESC) WHERE ((job_kind = 'library_edition_artwork_v1'::text) AND (COALESCE((job_args ->> 'front_only'::text), 'false'::text) = 'false'::text));


--
-- Name: local_matching_receipt_group_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX local_matching_receipt_group_idx ON public.local_matching_receipt USING btree (group_id);


--
-- Name: manual_matching_admission_group_created_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX manual_matching_admission_group_created_idx ON public.manual_matching_admission USING btree (group_id, created_at DESC);


--
-- Name: manual_matching_lookup_seal_operation_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX manual_matching_lookup_seal_operation_idx ON public.manual_matching_lookup_seal USING btree (lookup_operation_id);


--
-- Name: manual_picker_search_group_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX manual_picker_search_group_idx ON public.manual_picker_search USING btree (group_id, operation_id);


--
-- Name: matching_fallback_request_registration_one_search; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX matching_fallback_request_registration_one_search ON public.matching_fallback_request_registration USING btree (run_id, stage_index) WHERE (role = 'search'::text);


--
-- Name: matching_local_recheck_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX matching_local_recheck_due_idx ON public.matching_local_recheck USING btree (state, next_recheck_at);


--
-- Name: matching_local_recheck_publication_destination_position_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX matching_local_recheck_publication_destination_position_idx ON public.matching_local_recheck_publication USING btree (position_id, output_epoch);


--
-- Name: matching_local_recheck_publication_live_predecessor_claim_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX matching_local_recheck_publication_live_predecessor_claim_key ON public.matching_local_recheck_publication USING btree (predecessor_claim_id) WHERE ((committed_at IS NULL) OR (NOT same_path));


--
-- Name: matching_local_recheck_publication_live_predecessor_position_id; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX matching_local_recheck_publication_live_predecessor_position_id ON public.matching_local_recheck_publication USING btree (predecessor_position_id, output_epoch) WHERE ((committed_at IS NULL) OR (NOT same_path));


--
-- Name: matching_local_recheck_publication_recheck_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX matching_local_recheck_publication_recheck_idx ON public.matching_local_recheck_publication USING btree (recheck_id);


--
-- Name: matching_local_recheck_source_root_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX matching_local_recheck_source_root_idx ON public.matching_local_recheck_source USING btree (source_root_id);


--
-- Name: matching_local_recheck_source_unlink_target_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX matching_local_recheck_source_unlink_target_idx ON public.matching_local_recheck_source USING hash (unlink_target);


--
-- Name: matching_provider_dependency_pending_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX matching_provider_dependency_pending_idx ON public.matching_provider_dependency USING btree (request_id) WHERE (terminal_outcome IS NULL);


--
-- Name: matching_run_active_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX matching_run_active_idx ON public.matching_run USING btree (state) WHERE (state = ANY (ARRAY['queued'::text, 'running'::text, 'waiting_provider'::text, 'waiting_policy'::text]));


--
-- Name: matching_run_operation_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX matching_run_operation_id_idx ON public.matching_run USING btree (operation_id);


--
-- Name: media_metadata_result_current_sha256_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX media_metadata_result_current_sha256_idx ON public.media_metadata_result USING btree (source_sha256) WHERE (source_sha256 IS NOT NULL);


--
-- Name: musicbrainz_accepted_alias_target_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX musicbrainz_accepted_alias_target_idx ON public.musicbrainz_accepted_alias USING btree (provider_id, entity_kind, target_mbid);


--
-- Name: musicbrainz_alias_old_identity_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX musicbrainz_alias_old_identity_idx ON public.musicbrainz_accepted_alias USING btree (provider_id, entity_kind, old_provider_key);


--
-- Name: musicbrainz_alias_target_identity_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX musicbrainz_alias_target_identity_idx ON public.musicbrainz_accepted_alias USING btree (provider_id, entity_kind, target_provider_key);


--
-- Name: musicbrainz_manual_entity_receipt_retired_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX musicbrainz_manual_entity_receipt_retired_idx ON public.musicbrainz_manual_entity_receipt USING btree (provider_id, entity_kind, old_provider_entity_id);


--
-- Name: musicbrainz_manual_release_receipt_retired_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX musicbrainz_manual_release_receipt_retired_idx ON public.musicbrainz_manual_release_receipt USING btree (provider_id, retired_mbid);


--
-- Name: musicbrainz_retired_identity_alias_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX musicbrainz_retired_identity_alias_idx ON public.musicbrainz_binding_eligibility USING btree (provider_id, entity_kind, retired_mbid) WHERE (retired_mbid IS NOT NULL);


--
-- Name: obsolete_publication_output_cleanup_state_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX obsolete_publication_output_cleanup_state_idx ON public.obsolete_publication_output_cleanup USING btree (state);


--
-- Name: operation_active_source_analysis_work_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX operation_active_source_analysis_work_idx ON public.operation USING btree (target_work_id) WHERE ((state = ANY (ARRAY['queued'::text, 'running'::text])) AND (target_work_id IS NOT NULL));


--
-- Name: operation_active_source_root_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX operation_active_source_root_idx ON public.operation USING btree (target_source_root_id) WHERE ((kind = 'scan_source'::text) AND (state = ANY (ARRAY['queued'::text, 'running'::text])));


--
-- Name: operation_active_updated_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX operation_active_updated_at_idx ON public.operation USING btree (updated_at) WHERE (state = ANY (ARRAY['queued'::text, 'running'::text, 'failed'::text]));


--
-- Name: operation_one_active_installation; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX operation_one_active_installation ON public.operation USING btree (target_installation_id) WHERE ((kind <> 'move_tools_root'::text) AND (state = ANY (ARRAY['queued'::text, 'running'::text])));


--
-- Name: operation_one_active_source_root_scan; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX operation_one_active_source_root_scan ON public.operation USING btree (target_source_root_id) WHERE ((kind = 'scan_source'::text) AND (state = ANY (ARRAY['queued'::text, 'running'::text])));


--
-- Name: operation_one_active_tools_root_move; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX operation_one_active_tools_root_move ON public.operation USING btree (kind) WHERE ((kind = 'move_tools_root'::text) AND (state = ANY (ARRAY['queued'::text, 'running'::text])));


--
-- Name: operation_scan_source_updated_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX operation_scan_source_updated_at_idx ON public.operation USING btree (updated_at) WHERE ((kind = 'scan_source'::text) AND (state = ANY (ARRAY['queued'::text, 'running'::text])));


--
-- Name: operation_source_work_hold_one_active_work; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX operation_source_work_hold_one_active_work ON public.operation_source_work_hold USING btree (work_id);


--
-- Name: operation_target_installation_active_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX operation_target_installation_active_idx ON public.operation USING btree (target_installation_id) WHERE (state = ANY (ARRAY['queued'::text, 'running'::text]));


--
-- Name: operation_target_source_root_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX operation_target_source_root_idx ON public.operation USING btree (target_source_root_id) WHERE (target_source_root_id IS NOT NULL);


--
-- Name: output_reset_one_unresolved_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX output_reset_one_unresolved_idx ON public.output_reset_journal USING btree ((true)) WHERE (state <> 'finished'::text);


--
-- Name: provider_artist_lower_provider_key_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX provider_artist_lower_provider_key_idx ON public.provider_artist USING btree (lower(provider_key));


--
-- Name: provider_local_artist_provider_id_binding_provider_key_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX provider_local_artist_provider_id_binding_provider_key_idx ON public.provider_local_artist USING btree (provider_id, binding_provider_key);


--
-- Name: provider_local_recording_provider_id_binding_provider_key_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX provider_local_recording_provider_id_binding_provider_key_idx ON public.provider_local_recording USING btree (provider_id, binding_provider_key);


--
-- Name: provider_local_release_provider_id_binding_provider_key_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX provider_local_release_provider_id_binding_provider_key_idx ON public.provider_local_release USING btree (provider_id, binding_provider_key);


--
-- Name: provider_local_track_provider_id_binding_provider_key_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX provider_local_track_provider_id_binding_provider_key_idx ON public.provider_local_track USING btree (provider_id, binding_provider_key);


--
-- Name: provider_local_track_provider_id_binding_release_id_binding_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX provider_local_track_provider_id_binding_release_id_binding_idx ON public.provider_local_track USING btree (provider_id, binding_release_id, binding_provider_key);


--
-- Name: provider_musicbrainz_enrichment_outstanding_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX provider_musicbrainz_enrichment_outstanding_idx ON public.provider_musicbrainz_enrichment USING btree (provider_source_id, configuration_identity, predecessor_kind, predecessor_mbid) WHERE (outstanding_deliveries <> '{}'::jsonb);


--
-- Name: provider_musicbrainz_enrichment_pending_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX provider_musicbrainz_enrichment_pending_idx ON public.provider_musicbrainz_enrichment USING btree (provider_source_id, configuration_identity, predecessor_kind, predecessor_mbid) WHERE (settled_at IS NULL);


--
-- Name: provider_release_track_provider_recording_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX provider_release_track_provider_recording_idx ON public.provider_release_track USING btree (provider_id, recording_id);


--
-- Name: provider_source_entity_provider_key_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX provider_source_entity_provider_key_idx ON public.provider_source_entity USING btree (provider_id, entity_kind, provider_key);


--
-- Name: provider_source_release_track_position_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX provider_source_release_track_position_idx ON public.provider_source_release_track USING btree (provider_source_id, release_id, medium, "position") WHERE present;


--
-- Name: provider_source_release_track_provider_recording_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX provider_source_release_track_provider_recording_idx ON public.provider_source_release_track USING btree (provider_id, recording_id);


--
-- Name: provider_source_release_track_provider_release_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX provider_source_release_track_provider_release_idx ON public.provider_source_release_track USING btree (provider_id, release_id);


--
-- Name: publication_automatic_album_cover_demand_job_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_automatic_album_cover_demand_job_idx ON public.publication_automatic_album_cover_demand USING btree (job_id) WHERE (NOT exhausted);


--
-- Name: publication_automatic_album_local_operation_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_automatic_album_local_operation_idx ON public.publication_automatic_album USING btree (local_operation_id) WHERE (local_operation_id IS NOT NULL);


--
-- Name: publication_automatic_album_lyrics_demand_job_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_automatic_album_lyrics_demand_job_idx ON public.publication_automatic_album_lyrics_demand USING btree (job_id) WHERE (NOT exhausted);


--
-- Name: publication_automatic_album_position_active_job_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX publication_automatic_album_position_active_job_idx ON public.publication_automatic_album_position USING btree (position_job_id) WHERE (NOT done);


--
-- Name: publication_automatic_album_receipt_operation_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_automatic_album_receipt_operation_idx ON public.publication_automatic_album USING btree (receipt_operation_id) WHERE (receipt_operation_id IS NOT NULL);


--
-- Name: publication_cleanup_hold_location_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_cleanup_hold_location_idx ON public.publication_source_hold USING btree (source_location_id);


--
-- Name: publication_cleanup_hold_wait_location_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_cleanup_hold_wait_location_idx ON public.publication_source_cleanup_hold_wait USING btree (source_location_id);


--
-- Name: publication_cleanup_hold_wait_work_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_cleanup_hold_wait_work_idx ON public.publication_source_cleanup_hold_wait USING btree (work_id);


--
-- Name: publication_cleanup_hold_work_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_cleanup_hold_work_idx ON public.publication_source_hold USING btree (work_id);


--
-- Name: publication_execution_claim_state_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_execution_claim_state_idx ON public.publication_execution_claim USING btree (state);


--
-- Name: publication_install_endpoint_operation_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_install_endpoint_operation_idx ON public.publication_install_endpoint USING btree (operation_id, permit_kind);


--
-- Name: publication_install_endpoint_unique; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX publication_install_endpoint_unique ON public.publication_install_endpoint USING btree (epoch, endpoint_kind, endpoint_digest);


--
-- Name: publication_lyrics_lookup_operation_id_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX publication_lyrics_lookup_operation_id_key ON public.publication_lyrics_lookup USING btree (operation_id);


--
-- Name: publication_namespace_claim_owner_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_namespace_claim_owner_idx ON public.publication_namespace_claim USING btree (owner_position_id);


--
-- Name: publication_namespace_reservation_position_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_namespace_reservation_position_idx ON public.publication_namespace_reservation USING btree (position_id);


--
-- Name: publication_ordinary_install_predecessor_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_ordinary_install_predecessor_idx ON public.publication_ordinary_install_permit USING btree (predecessor_position_id) WHERE (predecessor_position_id IS NOT NULL);


--
-- Name: publication_ordinary_install_target_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX publication_ordinary_install_target_idx ON public.publication_ordinary_install_permit USING btree (epoch, relative_path);


--
-- Name: publication_prepared_install_permit_epoch_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_prepared_install_permit_epoch_idx ON public.publication_prepared_install_permit USING btree (epoch);


--
-- Name: publication_source_cleanup_request_position_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_source_cleanup_request_position_idx ON public.publication_source_cleanup_request USING btree (position_id);


--
-- Name: publication_source_hold_receipt_track_source_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_source_hold_receipt_track_source_idx ON public.publication_source_hold USING btree (receipt_track_source_id, operation_id) WHERE (receipt_track_source_id IS NOT NULL);


--
-- Name: publication_source_hold_source_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_source_hold_source_idx ON public.publication_source_hold USING btree (source_root_id, source_location_id, work_id, media_variant_id);


--
-- Name: publication_workspace_cleanup_page_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_workspace_cleanup_page_idx ON public.publication_workspace USING btree (kind, id);


--
-- Name: release_publication_cover_acquisition_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX release_publication_cover_acquisition_idx ON public.release_publication_cover USING btree (release_id) WHERE (acquisition_owner IS NOT NULL);


--
-- Name: release_track_recording_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX release_track_recording_id_idx ON public.release_track USING btree (recording_id);


--
-- Name: release_track_track_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX release_track_track_id_idx ON public.release_track USING btree (track_id);


--
-- Name: scan_pipeline_analysis_open_work; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX scan_pipeline_analysis_open_work ON public.scan_pipeline_analysis USING btree (work_id, step) WHERE (outcome IS NULL);


--
-- Name: scan_pipeline_analysis_operation; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX scan_pipeline_analysis_operation ON public.scan_pipeline_analysis USING btree (operation_id) WHERE (operation_id IS NOT NULL);


--
-- Name: scan_pipeline_publication_child; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX scan_pipeline_publication_child ON public.scan_pipeline_publication USING btree (operation_id);


--
-- Name: scan_pipeline_publication_request_pending; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX scan_pipeline_publication_request_pending ON public.scan_pipeline_publication_request USING btree (output_epoch, position_id, generation) WHERE (settled_at IS NULL);


--
-- Name: scan_pipeline_run_pending_grouping; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX scan_pipeline_run_pending_grouping ON public.scan_pipeline_run USING btree (scan_operation_id, scan_attempt) WHERE grouping_pending;


--
-- Name: source_analysis_artifact_cleanup_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX source_analysis_artifact_cleanup_idx ON public.source_analysis_artifact USING btree (state) WHERE (state = ANY (ARRAY['cleanup_eligible'::text, 'cleanup_failed'::text]));


--
-- Name: source_analysis_artifact_cleanup_one_claim_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX source_analysis_artifact_cleanup_one_claim_idx ON public.source_analysis_artifact_cleanup_item USING btree (artifact_id) WHERE (state = 'claimed'::text);


--
-- Name: source_analysis_artifact_cleanup_operation_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX source_analysis_artifact_cleanup_operation_idx ON public.source_analysis_artifact_cleanup_item USING btree (operation_id, operation_attempt, job_id);


--
-- Name: source_analysis_artifact_work_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX source_analysis_artifact_work_idx ON public.source_analysis_artifact USING btree (work_id);


--
-- Name: source_analysis_step_pending_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX source_analysis_step_pending_idx ON public.source_analysis_step USING btree (work_id) WHERE (state = 'pending'::text);


--
-- Name: source_analysis_step_success_metadata_result_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX source_analysis_step_success_metadata_result_idx ON public.source_analysis_step USING btree (success_metadata_result_id) WHERE (success_metadata_result_id IS NOT NULL);


--
-- Name: source_analysis_work_current_location_id_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX source_analysis_work_current_location_id_key ON public.source_analysis_work USING btree (current_location_id) WHERE (current_location_id IS NOT NULL);


--
-- Name: source_cleanup_item_operation_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX source_cleanup_item_operation_idx ON public.source_cleanup_item USING btree (operation_id);


--
-- Name: source_cleanup_item_state_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX source_cleanup_item_state_idx ON public.source_cleanup_item USING btree (state);


--
-- Name: source_location_media_variant_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX source_location_media_variant_idx ON public.source_location USING btree (media_variant_id);


--
-- Name: source_location_root_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX source_location_root_id_idx ON public.source_location USING btree (source_root_id);


--
-- Name: source_scan_candidate_operation_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX source_scan_candidate_operation_idx ON public.source_scan_candidate USING btree (operation_id);


--
-- Name: source_work_variant_identity_media_variant_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX source_work_variant_identity_media_variant_id_idx ON public.source_work_variant_identity USING btree (media_variant_id);


--
-- Name: tool_installation_package_platform_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX tool_installation_package_platform_idx ON public.tool_installation USING btree (package_kind, platform_goos, platform_goarch);


--
-- Name: track_publication_attempt_phase_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX track_publication_attempt_phase_idx ON public.track_publication_attempt USING btree (phase);


--
-- Name: track_publication_attempt_workspace_path_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX track_publication_attempt_workspace_path_idx ON public.track_publication_attempt USING btree (((prepared_candidate ->> 'output_path'::text)), ((prepared_candidate ->> 'directory_name'::text))) WHERE (prepared_candidate IS NOT NULL);


--
-- Name: track_publication_epoch_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX track_publication_epoch_idx ON public.track_publication USING btree (epoch);


--
-- Name: track_source_media_variant_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX track_source_media_variant_idx ON public.track_source USING btree (media_variant_id);


--
-- Name: track_source_one_selected_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX track_source_one_selected_idx ON public.track_source USING btree (track_id) WHERE selected;


--
-- Name: track_source_source_metadata_result_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX track_source_source_metadata_result_idx ON public.track_source USING btree (source_metadata_result_id) WHERE (source_metadata_result_id IS NOT NULL);


--
-- Name: musicbrainz_accepted_alias 00_musicbrainz_alias_eligibility; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER "00_musicbrainz_alias_eligibility" AFTER INSERT OR DELETE OR UPDATE ON public.musicbrainz_accepted_alias FOR EACH ROW EXECUTE FUNCTION public.maintain_musicbrainz_alias_eligibility();


--
-- Name: provider_artist 00_musicbrainz_registry_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER "00_musicbrainz_registry_identity" AFTER INSERT OR UPDATE OF provider_id, provider_key ON public.provider_artist FOR EACH ROW EXECUTE FUNCTION public.provision_musicbrainz_registry_identity('artist');


--
-- Name: provider_recording 00_musicbrainz_registry_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER "00_musicbrainz_registry_identity" AFTER INSERT OR UPDATE OF provider_id, provider_key ON public.provider_recording FOR EACH ROW EXECUTE FUNCTION public.provision_musicbrainz_registry_identity('recording');


--
-- Name: provider_release 00_musicbrainz_registry_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER "00_musicbrainz_registry_identity" AFTER INSERT OR UPDATE OF provider_id, provider_key ON public.provider_release FOR EACH ROW EXECUTE FUNCTION public.provision_musicbrainz_registry_identity('release');


--
-- Name: provider_local_recording advance_catalog_edge_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_catalog_edge_revisions AFTER INSERT OR DELETE ON public.provider_local_recording FOR EACH ROW EXECUTE FUNCTION public.advance_catalog_edge_revisions();


--
-- Name: provider_local_release advance_catalog_edge_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_catalog_edge_revisions AFTER INSERT OR DELETE ON public.provider_local_release FOR EACH ROW EXECUTE FUNCTION public.advance_catalog_edge_revisions();


--
-- Name: provider_local_track advance_catalog_edge_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_catalog_edge_revisions AFTER INSERT OR DELETE ON public.provider_local_track FOR EACH ROW EXECUTE FUNCTION public.advance_catalog_edge_revisions();


--
-- Name: release_track advance_catalog_edge_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_catalog_edge_revisions AFTER INSERT OR DELETE ON public.release_track FOR EACH ROW EXECUTE FUNCTION public.advance_catalog_edge_revisions();


--
-- Name: provider_local_recording advance_catalog_edge_revisions_on_update; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_catalog_edge_revisions_on_update AFTER UPDATE ON public.provider_local_recording FOR EACH ROW WHEN ((((old.provider_id IS DISTINCT FROM new.provider_id) OR (old.provider_recording_id IS DISTINCT FROM new.provider_recording_id)) OR (old.local_recording_id IS DISTINCT FROM new.local_recording_id))) EXECUTE FUNCTION public.advance_catalog_edge_revisions();


--
-- Name: provider_local_release advance_catalog_edge_revisions_on_update; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_catalog_edge_revisions_on_update AFTER UPDATE ON public.provider_local_release FOR EACH ROW WHEN ((((old.provider_id IS DISTINCT FROM new.provider_id) OR (old.provider_release_id IS DISTINCT FROM new.provider_release_id)) OR (old.local_release_id IS DISTINCT FROM new.local_release_id))) EXECUTE FUNCTION public.advance_catalog_edge_revisions();


--
-- Name: provider_local_track advance_catalog_edge_revisions_on_update; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_catalog_edge_revisions_on_update AFTER UPDATE ON public.provider_local_track FOR EACH ROW WHEN ((((old.provider_id IS DISTINCT FROM new.provider_id) OR (old.provider_track_id IS DISTINCT FROM new.provider_track_id)) OR (old.local_track_id IS DISTINCT FROM new.local_track_id))) EXECUTE FUNCTION public.advance_catalog_edge_revisions();


--
-- Name: provider_release_track advance_catalog_edge_revisions_on_update; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_catalog_edge_revisions_on_update AFTER UPDATE ON public.provider_release_track FOR EACH ROW WHEN (((old.id = new.id) AND ((old.release_id IS DISTINCT FROM new.release_id) OR (old.recording_id IS DISTINCT FROM new.recording_id)))) EXECUTE FUNCTION public.advance_catalog_edge_revisions();


--
-- Name: release_track advance_catalog_edge_revisions_on_update; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_catalog_edge_revisions_on_update AFTER UPDATE ON public.release_track FOR EACH ROW WHEN ((((old.release_id IS DISTINCT FROM new.release_id) OR (old.track_id IS DISTINCT FROM new.track_id)) OR (old.recording_id IS DISTINCT FROM new.recording_id))) EXECUTE FUNCTION public.advance_catalog_edge_revisions();


--
-- Name: musicbrainz_lookup_issue advance_musicbrainz_evidence_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_musicbrainz_evidence_revisions AFTER INSERT OR DELETE OR UPDATE ON public.musicbrainz_lookup_issue FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_evidence_revisions();


--
-- Name: provider_response_cache advance_musicbrainz_evidence_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_musicbrainz_evidence_revisions AFTER INSERT OR DELETE OR UPDATE OF provider_source_id, provider_id, cache_key, payload, fetched_at, revision, accepted_generation, accepted_payload_sha256, accepted_configuration_identity ON public.provider_response_cache FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_evidence_revisions();


--
-- Name: provider_source_entity advance_musicbrainz_evidence_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_musicbrainz_evidence_revisions AFTER INSERT OR DELETE OR UPDATE ON public.provider_source_entity FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_evidence_revisions();


--
-- Name: musicbrainz_accepted_alias advance_musicbrainz_graph_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_musicbrainz_graph_revisions AFTER INSERT OR DELETE OR UPDATE OF provider_id, entity_kind, old_mbid, target_mbid ON public.musicbrainz_accepted_alias FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions();


--
-- Name: musicbrainz_manual_entity_receipt advance_musicbrainz_graph_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_musicbrainz_graph_revisions AFTER INSERT OR DELETE OR UPDATE OF provider_id, entity_kind, old_provider_entity_id ON public.musicbrainz_manual_entity_receipt FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions();


--
-- Name: musicbrainz_manual_release_receipt advance_musicbrainz_graph_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_musicbrainz_graph_revisions AFTER INSERT OR DELETE OR UPDATE OF provider_id, retired_mbid ON public.musicbrainz_manual_release_receipt FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions('release');


--
-- Name: provider_artist advance_musicbrainz_graph_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_musicbrainz_graph_revisions AFTER INSERT OR DELETE OR UPDATE OF id, provider_id, provider_key ON public.provider_artist FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions('artist');


--
-- Name: provider_local_artist advance_musicbrainz_graph_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_musicbrainz_graph_revisions AFTER INSERT OR DELETE OR UPDATE OF provider_id, provider_artist_id, local_artist_id ON public.provider_local_artist FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions('artist');


--
-- Name: provider_recording advance_musicbrainz_graph_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_musicbrainz_graph_revisions AFTER INSERT OR DELETE OR UPDATE OF id, provider_id, provider_key ON public.provider_recording FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions('recording');


--
-- Name: provider_release advance_musicbrainz_graph_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_musicbrainz_graph_revisions AFTER INSERT OR DELETE OR UPDATE OF id, provider_id, provider_key ON public.provider_release FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_graph_revisions('release');


--
-- Name: release_track advance_release_track_edition_revisions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_release_track_edition_revisions AFTER INSERT OR DELETE ON public.release_track FOR EACH ROW EXECUTE FUNCTION public.advance_release_track_edition_revisions();


--
-- Name: release_track advance_release_track_edition_revisions_on_update; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER advance_release_track_edition_revisions_on_update AFTER UPDATE ON public.release_track FOR EACH ROW WHEN (((((((old.id IS DISTINCT FROM new.id) OR (old.release_id IS DISTINCT FROM new.release_id)) OR (old.track_id IS DISTINCT FROM new.track_id)) OR (old.recording_id IS DISTINCT FROM new.recording_id)) OR (old.medium IS DISTINCT FROM new.medium)) OR (old."position" IS DISTINCT FROM new."position"))) EXECUTE FUNCTION public.advance_release_track_edition_revisions();


--
-- Name: app_setting app_setting_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER app_setting_data_change AFTER INSERT OR DELETE OR UPDATE ON public.app_setting FOR EACH ROW EXECUTE FUNCTION public.notify_app_setting_data_change();


--
-- Name: app_setting artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.app_setting FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: incoming_group artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.incoming_group FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: incoming_group_matching_authority artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.incoming_group_matching_authority FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: incoming_group_member artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.incoming_group_member FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: incoming_group_member_location artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.incoming_group_member_location FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: incoming_matching_generation artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.incoming_matching_generation FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: matching_acquisition artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.matching_acquisition FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: matching_acquisition_phase artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.matching_acquisition_phase FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: matching_delivery artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.matching_delivery FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: matching_provider_dependency artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.matching_provider_dependency FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: matching_run artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER UPDATE ON public.matching_run FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: matching_run_target artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.matching_run_target FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: media_fingerprint_result artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER DELETE OR UPDATE ON public.media_fingerprint_result FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: media_metadata_result artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER DELETE OR UPDATE ON public.media_metadata_result FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: media_variant artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER DELETE OR UPDATE ON public.media_variant FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: operation artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER UPDATE ON public.operation FOR EACH ROW WHEN ((old.kind = 'matching_evaluation_v1'::text)) EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: provider artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER UPDATE OF code ON public.provider FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: provider_source artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER DELETE OR UPDATE ON public.provider_source FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: source_analysis_step artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.source_analysis_step FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: source_analysis_work artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.source_analysis_work FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: source_location artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.source_location FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: source_root artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER DELETE OR UPDATE ON public.source_root FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: source_work_variant_identity artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.source_work_variant_identity FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: track_source artist_search_invalidation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER artist_search_invalidation AFTER INSERT OR DELETE OR UPDATE ON public.track_source FOR EACH ROW EXECUTE FUNCTION public.invalidate_artist_search();


--
-- Name: local_release catalog_edge_owner_edition; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_edition AFTER INSERT OR DELETE ON public.local_release FOR EACH ROW EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('edition');


--
-- Name: local_release catalog_edge_owner_edition_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_edition_identity AFTER UPDATE ON public.local_release FOR EACH ROW WHEN ((old.id IS DISTINCT FROM new.id)) EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('edition');


--
-- Name: local_release catalog_edge_owner_edition_truncate; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_edition_truncate AFTER TRUNCATE ON public.local_release FOR EACH STATEMENT EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('edition');


--
-- Name: provider_recording catalog_edge_owner_provider_recording; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_provider_recording AFTER INSERT OR DELETE ON public.provider_recording FOR EACH ROW EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('provider_recording');


--
-- Name: provider_recording catalog_edge_owner_provider_recording_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_provider_recording_identity AFTER UPDATE ON public.provider_recording FOR EACH ROW WHEN ((old.id IS DISTINCT FROM new.id)) EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('provider_recording');


--
-- Name: provider_recording catalog_edge_owner_provider_recording_truncate; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_provider_recording_truncate AFTER TRUNCATE ON public.provider_recording FOR EACH STATEMENT EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('provider_recording');


--
-- Name: provider_release catalog_edge_owner_provider_release; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_provider_release AFTER INSERT OR DELETE ON public.provider_release FOR EACH ROW EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('provider_release');


--
-- Name: provider_release catalog_edge_owner_provider_release_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_provider_release_identity AFTER UPDATE ON public.provider_release FOR EACH ROW WHEN ((old.id IS DISTINCT FROM new.id)) EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('provider_release');


--
-- Name: provider_release catalog_edge_owner_provider_release_truncate; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_provider_release_truncate AFTER TRUNCATE ON public.provider_release FOR EACH STATEMENT EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('provider_release');


--
-- Name: provider_release_track catalog_edge_owner_provider_track; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_provider_track AFTER INSERT OR DELETE ON public.provider_release_track FOR EACH ROW EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('provider_track');


--
-- Name: provider_release_track catalog_edge_owner_provider_track_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_provider_track_identity AFTER UPDATE ON public.provider_release_track FOR EACH ROW WHEN ((old.id IS DISTINCT FROM new.id)) EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('provider_track');


--
-- Name: provider_release_track catalog_edge_owner_provider_track_truncate; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_provider_track_truncate AFTER TRUNCATE ON public.provider_release_track FOR EACH STATEMENT EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('provider_track');


--
-- Name: local_recording catalog_edge_owner_recording_binding; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_recording_binding AFTER INSERT OR DELETE ON public.local_recording FOR EACH ROW EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('recording_binding');


--
-- Name: local_recording catalog_edge_owner_recording_binding_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_recording_binding_identity AFTER UPDATE ON public.local_recording FOR EACH ROW WHEN ((old.id IS DISTINCT FROM new.id)) EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('recording_binding');


--
-- Name: local_recording catalog_edge_owner_recording_binding_truncate; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_recording_binding_truncate AFTER TRUNCATE ON public.local_recording FOR EACH STATEMENT EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('recording_binding');


--
-- Name: provider_recording catalog_edge_owner_recording_layout; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_recording_layout AFTER INSERT OR DELETE ON public.provider_recording FOR EACH ROW EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('recording_layout');


--
-- Name: provider_recording catalog_edge_owner_recording_layout_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_recording_layout_identity AFTER UPDATE ON public.provider_recording FOR EACH ROW WHEN ((old.id IS DISTINCT FROM new.id)) EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('recording_layout');


--
-- Name: provider_recording catalog_edge_owner_recording_layout_truncate; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_recording_layout_truncate AFTER TRUNCATE ON public.provider_recording FOR EACH STATEMENT EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('recording_layout');


--
-- Name: local_recording catalog_edge_owner_recording_positions; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_recording_positions AFTER INSERT OR DELETE ON public.local_recording FOR EACH ROW EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('recording_positions');


--
-- Name: local_recording catalog_edge_owner_recording_positions_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_recording_positions_identity AFTER UPDATE ON public.local_recording FOR EACH ROW WHEN ((old.id IS DISTINCT FROM new.id)) EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('recording_positions');


--
-- Name: local_recording catalog_edge_owner_recording_positions_truncate; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_recording_positions_truncate AFTER TRUNCATE ON public.local_recording FOR EACH STATEMENT EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('recording_positions');


--
-- Name: provider_release catalog_edge_owner_release_layout; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_release_layout AFTER INSERT OR DELETE ON public.provider_release FOR EACH ROW EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('release_layout');


--
-- Name: provider_release catalog_edge_owner_release_layout_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_release_layout_identity AFTER UPDATE ON public.provider_release FOR EACH ROW WHEN ((old.id IS DISTINCT FROM new.id)) EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('release_layout');


--
-- Name: provider_release catalog_edge_owner_release_layout_truncate; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_release_layout_truncate AFTER TRUNCATE ON public.provider_release FOR EACH STATEMENT EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('release_layout');


--
-- Name: local_track catalog_edge_owner_track_binding; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_track_binding AFTER INSERT OR DELETE ON public.local_track FOR EACH ROW EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('track_binding');


--
-- Name: local_track catalog_edge_owner_track_binding_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_track_binding_identity AFTER UPDATE ON public.local_track FOR EACH ROW WHEN ((old.id IS DISTINCT FROM new.id)) EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('track_binding');


--
-- Name: local_track catalog_edge_owner_track_binding_truncate; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_track_binding_truncate AFTER TRUNCATE ON public.local_track FOR EACH STATEMENT EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('track_binding');


--
-- Name: provider_release_track catalog_edge_owner_track_layout; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_track_layout AFTER INSERT OR DELETE ON public.provider_release_track FOR EACH ROW EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('track_layout');


--
-- Name: provider_release_track catalog_edge_owner_track_layout_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_track_layout_identity AFTER UPDATE ON public.provider_release_track FOR EACH ROW WHEN ((old.id IS DISTINCT FROM new.id)) EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('track_layout');


--
-- Name: provider_release_track catalog_edge_owner_track_layout_truncate; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER catalog_edge_owner_track_layout_truncate AFTER TRUNCATE ON public.provider_release_track FOR EACH STATEMENT EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner('track_layout');


--
-- Name: incoming_group incoming_group_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER incoming_group_data_change AFTER INSERT OR DELETE OR UPDATE ON public.incoming_group FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_group_data_change();


--
-- Name: incoming_group_matching_authority incoming_group_matching_authority_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER incoming_group_matching_authority_data_change AFTER INSERT OR DELETE OR UPDATE ON public.incoming_group_matching_authority FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_group_matching_authority_data_change();


--
-- Name: incoming_group_member incoming_group_member_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER incoming_group_member_data_change AFTER INSERT OR DELETE OR UPDATE ON public.incoming_group_member FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_group_member_data_change();


--
-- Name: incoming_grouping_state incoming_grouping_state_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER incoming_grouping_state_data_change AFTER UPDATE ON public.incoming_grouping_state FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_grouping_state_data_change();


--
-- Name: incoming_match_evaluation incoming_match_evaluation_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER incoming_match_evaluation_data_change AFTER INSERT OR DELETE OR UPDATE ON public.incoming_match_evaluation FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_match_evaluation_data_change();


--
-- Name: incoming_match_evaluation_location incoming_match_evaluation_location_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER incoming_match_evaluation_location_data_change AFTER INSERT OR DELETE OR UPDATE ON public.incoming_match_evaluation_location FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_match_evaluation_location_data_change();


--
-- Name: incoming_match_evaluation_member incoming_match_evaluation_member_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER incoming_match_evaluation_member_data_change AFTER INSERT OR DELETE OR UPDATE ON public.incoming_match_evaluation_member FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_match_evaluation_member_data_change();


--
-- Name: provider invalidate_musicbrainz_provider; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER invalidate_musicbrainz_provider AFTER UPDATE OF code ON public.provider FOR EACH ROW EXECUTE FUNCTION public.invalidate_musicbrainz_source_evidence();


--
-- Name: app_setting invalidate_musicbrainz_settings; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER invalidate_musicbrainz_settings AFTER INSERT OR DELETE OR UPDATE ON public.app_setting FOR EACH ROW EXECUTE FUNCTION public.invalidate_musicbrainz_source_evidence();


--
-- Name: provider_source invalidate_musicbrainz_source; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER invalidate_musicbrainz_source AFTER DELETE OR UPDATE ON public.provider_source FOR EACH ROW EXECUTE FUNCTION public.invalidate_musicbrainz_source_evidence();


--
-- Name: library_artist_photo library_artist_photo_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER library_artist_photo_data_change AFTER INSERT OR DELETE OR UPDATE ON public.library_artist_photo FOR EACH ROW EXECUTE FUNCTION public.notify_library_artist_photo_data_change();


--
-- Name: operation library_deletion_operation_update_guard; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER library_deletion_operation_update_guard BEFORE UPDATE ON public.operation FOR EACH ROW EXECUTE FUNCTION public.guard_library_deletion_operation_update();


--
-- Name: local_artist local_artist_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER local_artist_data_change AFTER INSERT OR DELETE OR UPDATE ON public.local_artist FOR EACH ROW EXECUTE FUNCTION public.notify_local_artist_data_change();


--
-- Name: local_matching_receipt local_matching_receipt_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER local_matching_receipt_immutable BEFORE DELETE OR UPDATE ON public.local_matching_receipt FOR EACH ROW EXECUTE FUNCTION public.reject_local_matching_receipt_mutation();


--
-- Name: local_recording local_recording_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER local_recording_data_change AFTER INSERT OR DELETE OR UPDATE ON public.local_recording FOR EACH ROW EXECUTE FUNCTION public.notify_local_recording_data_change();


--
-- Name: local_recording local_recording_requires_release_track; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER local_recording_requires_release_track AFTER INSERT OR UPDATE OF id ON public.local_recording DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_local_recording_release_track_parent();


--
-- Name: local_release local_release_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER local_release_data_change AFTER INSERT OR DELETE OR UPDATE ON public.local_release FOR EACH ROW EXECUTE FUNCTION public.notify_local_release_data_change();


--
-- Name: local_release local_release_requires_artist; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER local_release_requires_artist AFTER INSERT OR UPDATE OF id ON public.local_release DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_local_release_artist_parent();


--
-- Name: local_track local_track_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER local_track_data_change AFTER INSERT OR DELETE OR UPDATE ON public.local_track FOR EACH ROW EXECUTE FUNCTION public.notify_local_track_data_change();


--
-- Name: manual_matching_receipt manual_matching_receipt_delete_write_once; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER manual_matching_receipt_delete_write_once BEFORE DELETE ON public.manual_matching_receipt FOR EACH ROW EXECUTE FUNCTION public.reject_manual_matching_receipt_mutation();


--
-- Name: manual_matching_receipt manual_matching_receipt_retirement_guard; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER manual_matching_receipt_retirement_guard BEFORE INSERT OR UPDATE ON public.manual_matching_receipt FOR EACH ROW EXECUTE FUNCTION public.guard_manual_matching_receipt_retirement();


--
-- Name: manual_matching_receipt manual_matching_receipt_retirement_settled; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER manual_matching_receipt_retirement_settled AFTER UPDATE ON public.manual_matching_receipt DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_manual_matching_receipt_retirement();


--
-- Name: manual_picker_search_result manual_picker_search_result_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER manual_picker_search_result_immutable BEFORE UPDATE ON public.manual_picker_search_result FOR EACH ROW EXECUTE FUNCTION public.reject_manual_picker_search_result_mutation();


--
-- Name: position_source_authority manual_track_authority; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER manual_track_authority AFTER INSERT OR DELETE OR UPDATE ON public.position_source_authority FOR EACH ROW EXECUTE FUNCTION public.advance_manual_track_revision();


--
-- Name: local_track manual_track_created; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER manual_track_created AFTER INSERT ON public.local_track FOR EACH ROW EXECUTE FUNCTION public.advance_manual_track_revision();


--
-- Name: track_publication manual_track_current; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER manual_track_current AFTER INSERT OR DELETE OR UPDATE OF generation ON public.track_publication FOR EACH ROW EXECUTE FUNCTION public.advance_manual_track_revision();


--
-- Name: release_track manual_track_metadata; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER manual_track_metadata AFTER UPDATE OF metadata_revision ON public.release_track FOR EACH ROW EXECUTE FUNCTION public.advance_manual_track_revision();


--
-- Name: track_source manual_track_source; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER manual_track_source AFTER INSERT OR DELETE OR UPDATE ON public.track_source FOR EACH ROW EXECUTE FUNCTION public.advance_manual_track_revision();


--
-- Name: matching_acquisition_phase matching_acquisition_phase_append_only; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER matching_acquisition_phase_append_only BEFORE DELETE OR UPDATE ON public.matching_acquisition_phase FOR EACH ROW EXECUTE FUNCTION public.reject_matching_acquisition_phase_mutation();


--
-- Name: matching_apply_receipt matching_apply_receipt_write_once; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER matching_apply_receipt_write_once BEFORE DELETE OR UPDATE ON public.matching_apply_receipt FOR EACH ROW EXECUTE FUNCTION public.reject_matching_apply_receipt_mutation();


--
-- Name: matching_provider_dependency matching_artist_response_guard; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER matching_artist_response_guard BEFORE UPDATE ON public.matching_provider_dependency FOR EACH ROW EXECUTE FUNCTION public.guard_matching_artist_response();


--
-- Name: matching_fallback_request_registration matching_fallback_request_registration_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER matching_fallback_request_registration_immutable BEFORE DELETE OR UPDATE ON public.matching_fallback_request_registration FOR EACH ROW EXECUTE FUNCTION public.reject_matching_fallback_request_registration_mutation();


--
-- Name: matching_fallback_search_receipt matching_fallback_search_receipt_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER matching_fallback_search_receipt_immutable BEFORE DELETE OR UPDATE ON public.matching_fallback_search_receipt FOR EACH ROW EXECUTE FUNCTION public.reject_matching_fallback_search_receipt_mutation();


--
-- Name: matching_local_recheck matching_local_recheck_incumbent_guard; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER matching_local_recheck_incumbent_guard BEFORE UPDATE ON public.matching_local_recheck FOR EACH ROW EXECUTE FUNCTION public.guard_matching_local_recheck_incumbent();


--
-- Name: matching_local_recheck_publication matching_local_recheck_publication_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER matching_local_recheck_publication_immutable BEFORE UPDATE ON public.matching_local_recheck_publication FOR EACH ROW EXECUTE FUNCTION public.guard_matching_local_recheck_publication();


--
-- Name: matching_run matching_run_quiescence_timestamp_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER matching_run_quiescence_timestamp_immutable BEFORE INSERT OR UPDATE OF quiesced_at ON public.matching_run FOR EACH ROW EXECUTE FUNCTION public.protect_matching_run_quiescence_timestamp();


--
-- Name: matching_run_retirement_authorization matching_run_retirement_authorization_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER matching_run_retirement_authorization_immutable BEFORE DELETE OR UPDATE ON public.matching_run_retirement_authorization FOR EACH ROW EXECUTE FUNCTION public.reject_matching_run_retirement_authorization_mutation();


--
-- Name: matching_run_retirement_authorization matching_run_retirement_authorization_validate; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER matching_run_retirement_authorization_validate BEFORE INSERT ON public.matching_run_retirement_authorization FOR EACH ROW EXECUTE FUNCTION public.validate_matching_run_retirement_authorization();


--
-- Name: media_fingerprint_result media_fingerprint_result_identity_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER media_fingerprint_result_identity_immutable BEFORE UPDATE ON public.media_fingerprint_result FOR EACH ROW EXECUTE FUNCTION public.source_fingerprint_result_identity_immutable();


--
-- Name: media_metadata_result media_metadata_result_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER media_metadata_result_data_change AFTER UPDATE ON public.media_metadata_result FOR EACH ROW EXECUTE FUNCTION public.notify_media_metadata_result_data_change();


--
-- Name: media_probe_cache media_probe_cache_association_valid; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER media_probe_cache_association_valid BEFORE INSERT OR UPDATE ON public.media_probe_cache FOR EACH ROW EXECUTE FUNCTION public.validate_media_probe_cache_association();


--
-- Name: musicbrainz_accepted_alias musicbrainz_alias_issue_target_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER musicbrainz_alias_issue_target_immutable BEFORE UPDATE ON public.musicbrainz_accepted_alias FOR EACH ROW WHEN ((old.issue_target_mbid IS DISTINCT FROM new.issue_target_mbid)) EXECUTE FUNCTION public.reject_musicbrainz_alias_issue_target_change();


--
-- Name: provider_local_artist musicbrainz_binding_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER musicbrainz_binding_identity BEFORE INSERT OR UPDATE OF provider_id, provider_artist_id, binding_provider_key ON public.provider_local_artist FOR EACH ROW EXECUTE FUNCTION public.derive_musicbrainz_binding_identity();


--
-- Name: provider_local_recording musicbrainz_binding_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER musicbrainz_binding_identity BEFORE INSERT OR UPDATE OF provider_id, provider_recording_id, binding_provider_key ON public.provider_local_recording FOR EACH ROW EXECUTE FUNCTION public.derive_musicbrainz_binding_identity();


--
-- Name: provider_local_release musicbrainz_binding_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER musicbrainz_binding_identity BEFORE INSERT OR UPDATE OF provider_id, provider_release_id, binding_provider_key ON public.provider_local_release FOR EACH ROW EXECUTE FUNCTION public.derive_musicbrainz_binding_identity();


--
-- Name: provider_local_track musicbrainz_binding_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER musicbrainz_binding_identity BEFORE INSERT OR UPDATE OF provider_id, provider_track_id, binding_release_id, binding_provider_key ON public.provider_local_track FOR EACH ROW EXECUTE FUNCTION public.derive_musicbrainz_binding_identity();


--
-- Name: track_publication_attempt notify_pending_publication_update_after_attempt_delete; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER notify_pending_publication_update_after_attempt_delete AFTER DELETE ON public.track_publication_attempt FOR EACH ROW EXECUTE FUNCTION public.notify_pending_publication_update_after_attempt_delete();


--
-- Name: operation operation_change_notify; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER operation_change_notify AFTER INSERT OR DELETE OR UPDATE ON public.operation FOR EACH ROW EXECUTE FUNCTION public.notify_operation_change();


--
-- Name: operation operation_source_analysis_holds_guard; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER operation_source_analysis_holds_guard AFTER INSERT OR UPDATE ON public.operation DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_source_analysis_operation_holds();


--
-- Name: operation_source_work_hold operation_source_work_hold_guard; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER operation_source_work_hold_guard AFTER INSERT OR DELETE OR UPDATE ON public.operation_source_work_hold DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_source_analysis_operation_holds();


--
-- Name: operation_tool_read_hold operation_tool_read_hold_guard; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER operation_tool_read_hold_guard AFTER INSERT OR DELETE OR UPDATE ON public.operation_tool_read_hold DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_source_analysis_operation_holds();


--
-- Name: track_publication_attempt protect_ordinary_publication_install_attempt; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER protect_ordinary_publication_install_attempt BEFORE UPDATE ON public.track_publication_attempt FOR EACH ROW EXECUTE FUNCTION public.protect_ordinary_publication_install_attempt();


--
-- Name: track_publication protect_ordinary_publication_install_current; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER protect_ordinary_publication_install_current BEFORE DELETE OR UPDATE ON public.track_publication FOR EACH ROW EXECUTE FUNCTION public.protect_ordinary_publication_install_current();


--
-- Name: matching_local_recheck_publication protect_ordinary_publication_install_member; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER protect_ordinary_publication_install_member BEFORE DELETE OR UPDATE ON public.matching_local_recheck_publication FOR EACH ROW EXECUTE FUNCTION public.protect_ordinary_publication_install_member();


--
-- Name: publication_ordinary_install_permit protect_ordinary_publication_install_receipt; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER protect_ordinary_publication_install_receipt BEFORE UPDATE ON public.publication_ordinary_install_permit FOR EACH ROW EXECUTE FUNCTION public.protect_ordinary_publication_install_receipt();


--
-- Name: track_publication_attempt protect_prepared_publication_install_attempt; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER protect_prepared_publication_install_attempt BEFORE UPDATE ON public.track_publication_attempt FOR EACH ROW EXECUTE FUNCTION public.protect_prepared_publication_install_attempt();


--
-- Name: track_publication protect_prepared_publication_install_current; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER protect_prepared_publication_install_current BEFORE DELETE OR UPDATE ON public.track_publication FOR EACH ROW EXECUTE FUNCTION public.protect_prepared_publication_install_current();


--
-- Name: publication_prepared_install_permit protect_prepared_publication_install_receipt; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER protect_prepared_publication_install_receipt BEFORE UPDATE ON public.publication_prepared_install_permit FOR EACH ROW EXECUTE FUNCTION public.protect_prepared_publication_install_receipt();


--
-- Name: provider_artist_discography provider_artist_discography_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provider_artist_discography_data_change AFTER INSERT OR DELETE OR UPDATE ON public.provider_artist_discography FOR EACH ROW EXECUTE FUNCTION public.notify_provider_artist_discography_data_change();


--
-- Name: provider_release_track provider_layout_revision; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provider_layout_revision AFTER INSERT OR DELETE ON public.provider_release_track FOR EACH ROW EXECUTE FUNCTION public.advance_provider_layout_revisions();


--
-- Name: provider_source_release_track provider_layout_revision; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provider_layout_revision AFTER INSERT OR DELETE ON public.provider_source_release_track FOR EACH ROW EXECUTE FUNCTION public.advance_provider_layout_revisions();


--
-- Name: provider_recording provider_layout_revision_on_update; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provider_layout_revision_on_update AFTER UPDATE ON public.provider_recording FOR EACH ROW WHEN (((old.id = new.id) AND ((old.provider_id IS DISTINCT FROM new.provider_id) OR (old.provider_key IS DISTINCT FROM new.provider_key)))) EXECUTE FUNCTION public.advance_provider_layout_revisions();


--
-- Name: provider_release provider_layout_revision_on_update; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provider_layout_revision_on_update AFTER UPDATE ON public.provider_release FOR EACH ROW WHEN (((old.id = new.id) AND ((old.provider_id IS DISTINCT FROM new.provider_id) OR (old.provider_key IS DISTINCT FROM new.provider_key)))) EXECUTE FUNCTION public.advance_provider_layout_revisions();


--
-- Name: provider_release_track provider_layout_revision_on_update; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provider_layout_revision_on_update AFTER UPDATE ON public.provider_release_track FOR EACH ROW WHEN ((old.* IS DISTINCT FROM new.*)) EXECUTE FUNCTION public.advance_provider_layout_revisions();


--
-- Name: provider_source_release_track provider_layout_revision_on_update; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provider_layout_revision_on_update AFTER UPDATE ON public.provider_source_release_track FOR EACH ROW WHEN ((old.* IS DISTINCT FROM new.*)) EXECUTE FUNCTION public.advance_provider_layout_revisions();


--
-- Name: provider_local_artist provider_local_artist_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provider_local_artist_data_change AFTER INSERT OR DELETE OR UPDATE ON public.provider_local_artist FOR EACH ROW EXECUTE FUNCTION public.notify_provider_local_artist_data_change();


--
-- Name: provider_local_recording provider_local_recording_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provider_local_recording_data_change AFTER INSERT OR DELETE OR UPDATE ON public.provider_local_recording FOR EACH ROW EXECUTE FUNCTION public.notify_provider_local_recording_data_change();


--
-- Name: provider_local_release provider_local_release_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provider_local_release_data_change AFTER INSERT OR DELETE OR UPDATE ON public.provider_local_release FOR EACH ROW EXECUTE FUNCTION public.notify_provider_local_release_data_change();


--
-- Name: provider_source_entity provider_source_entity_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provider_source_entity_data_change AFTER INSERT OR DELETE OR UPDATE ON public.provider_source_entity FOR EACH ROW EXECUTE FUNCTION public.notify_provider_source_entity_data_change();


--
-- Name: provider_source_release_artist_credit provider_source_release_artist_credit_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provider_source_release_artist_credit_data_change AFTER INSERT OR DELETE OR UPDATE ON public.provider_source_release_artist_credit FOR EACH ROW EXECUTE FUNCTION public.notify_provider_source_release_artist_credit_data_change();


--
-- Name: provider_source_release_track provider_source_release_track_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provider_source_release_track_data_change AFTER INSERT OR DELETE OR UPDATE ON public.provider_source_release_track FOR EACH ROW EXECUTE FUNCTION public.notify_provider_source_release_track_data_change();


--
-- Name: local_track provision_track_edition_revision; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER provision_track_edition_revision AFTER INSERT ON public.local_track FOR EACH ROW EXECUTE FUNCTION public.provision_track_edition_revision();


--
-- Name: publication_attempt_cover_input publication_attempt_cover_input_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER publication_attempt_cover_input_immutable BEFORE DELETE OR UPDATE ON public.publication_attempt_cover_input FOR EACH ROW EXECUTE FUNCTION public.reject_publication_attempt_cover_input_mutation();


--
-- Name: publication_source_hold publication_cleanup_hold_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER publication_cleanup_hold_change AFTER DELETE OR UPDATE OF source_location_id, work_id ON public.publication_source_hold FOR EACH ROW EXECUTE FUNCTION public.notify_publication_cleanup_hold_change();


--
-- Name: publication_source_cleanup_hold_wait publication_cleanup_hold_registration; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER publication_cleanup_hold_registration AFTER INSERT ON public.publication_source_cleanup_hold_wait FOR EACH ROW EXECUTE FUNCTION public.notify_publication_cleanup_hold_registration();


--
-- Name: publication_cover_derivative publication_cover_derivative_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER publication_cover_derivative_immutable BEFORE DELETE OR UPDATE ON public.publication_cover_derivative FOR EACH ROW EXECUTE FUNCTION public.reject_publication_cover_derivative_mutation();


--
-- Name: publication_namespace_state publication_namespace_state_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER publication_namespace_state_data_change AFTER INSERT OR DELETE OR UPDATE ON public.publication_namespace_state FOR EACH ROW EXECUTE FUNCTION public.notify_publication_namespace_state_data_change();


--
-- Name: track_publication_attempt publication_operation_owner_attempt; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER publication_operation_owner_attempt AFTER INSERT OR DELETE OR UPDATE ON public.track_publication_attempt DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_publication_operation_owner_trigger();


--
-- Name: source_cleanup_item publication_operation_owner_cleanup_item; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER publication_operation_owner_cleanup_item AFTER INSERT OR DELETE OR UPDATE ON public.source_cleanup_item DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_publication_operation_owner_trigger();


--
-- Name: operation publication_operation_owner_operation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER publication_operation_owner_operation AFTER INSERT OR DELETE OR UPDATE ON public.operation DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_publication_operation_owner_trigger();


--
-- Name: source_cleanup_explicit_retry publication_operation_owner_retry_grant; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER publication_operation_owner_retry_grant AFTER INSERT OR DELETE OR UPDATE ON public.source_cleanup_explicit_retry DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_source_cleanup_explicit_retry_owner_trigger();


--
-- Name: source_cleanup_explicit_retry_item publication_operation_owner_retry_item; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER publication_operation_owner_retry_item AFTER INSERT OR DELETE OR UPDATE ON public.source_cleanup_explicit_retry_item DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_source_cleanup_explicit_retry_owner_trigger();


--
-- Name: operation publication_operation_owner_retry_operation; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER publication_operation_owner_retry_operation AFTER INSERT OR DELETE OR UPDATE ON public.operation DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_source_cleanup_explicit_retry_owner_trigger();


--
-- Name: publication_root_abandonment publication_root_abandonment_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER publication_root_abandonment_immutable BEFORE DELETE OR UPDATE ON public.publication_root_abandonment FOR EACH ROW EXECUTE FUNCTION public.reject_publication_root_abandonment_mutation();


--
-- Name: track_publication_attempt reconciliation_attempt_revision; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER reconciliation_attempt_revision AFTER INSERT OR DELETE ON public.track_publication_attempt FOR EACH ROW EXECUTE FUNCTION public.advance_publication_owner_revision();


--
-- Name: track_publication reconciliation_current_revision; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER reconciliation_current_revision AFTER INSERT OR DELETE OR UPDATE OF generation ON public.track_publication FOR EACH ROW EXECUTE FUNCTION public.advance_publication_owner_revision();


--
-- Name: recording_artist recording_artist_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER recording_artist_data_change AFTER INSERT OR DELETE OR UPDATE ON public.recording_artist FOR EACH ROW EXECUTE FUNCTION public.notify_recording_artist_data_change();


--
-- Name: release_artist release_artist_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER release_artist_data_change AFTER INSERT OR DELETE OR UPDATE ON public.release_artist FOR EACH ROW EXECUTE FUNCTION public.notify_release_artist_data_change();


--
-- Name: release_artist release_artist_preserves_old_parent; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER release_artist_preserves_old_parent AFTER DELETE OR UPDATE OF release_id ON public.release_artist DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_release_artist_old_parent();


--
-- Name: release_artist release_artist_prevent_orphaning_truncate; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER release_artist_prevent_orphaning_truncate BEFORE TRUNCATE ON public.release_artist FOR EACH STATEMENT EXECUTE FUNCTION public.prevent_release_artist_truncate_orphans();


--
-- Name: release_medium release_medium_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER release_medium_data_change AFTER INSERT OR DELETE OR UPDATE ON public.release_medium FOR EACH ROW EXECUTE FUNCTION public.notify_release_medium_data_change();


--
-- Name: release_publication_cover release_publication_cover_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER release_publication_cover_data_change AFTER INSERT OR DELETE OR UPDATE ON public.release_publication_cover FOR EACH ROW EXECUTE FUNCTION public.notify_release_publication_cover_data_change();


--
-- Name: release_track release_track_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER release_track_data_change AFTER INSERT OR DELETE OR UPDATE ON public.release_track FOR EACH ROW EXECUTE FUNCTION public.notify_release_track_data_change();


--
-- Name: release_track release_track_ensure_medium; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER release_track_ensure_medium BEFORE INSERT OR UPDATE OF release_id, medium ON public.release_track FOR EACH ROW EXECUTE FUNCTION public.ensure_release_medium_for_track();


--
-- Name: release_track release_track_preserves_old_parent; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER release_track_preserves_old_parent AFTER DELETE OR UPDATE OF release_id, recording_id ON public.release_track DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_release_track_old_parent();


--
-- Name: release_track release_track_prevent_orphaning_truncate; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER release_track_prevent_orphaning_truncate BEFORE TRUNCATE ON public.release_track FOR EACH STATEMENT EXECUTE FUNCTION public.prevent_release_track_truncate_orphans();


--
-- Name: source_analysis_step source_analysis_step_membership_guard; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER source_analysis_step_membership_guard AFTER INSERT OR DELETE OR UPDATE ON public.source_analysis_step DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_source_analysis_step_membership();


--
-- Name: source_analysis_work source_analysis_work_attachment_guard; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_analysis_work_attachment_guard BEFORE INSERT OR UPDATE OF current_location_id, invalidated_at ON public.source_analysis_work FOR EACH ROW EXECUTE FUNCTION public.source_analysis_work_attachment_guard();


--
-- Name: source_analysis_work_execution source_analysis_work_execution_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_analysis_work_execution_immutable BEFORE UPDATE ON public.source_analysis_work_execution FOR EACH ROW EXECUTE FUNCTION public.prevent_source_analysis_work_execution_mutation();


--
-- Name: source_analysis_work_execution source_analysis_work_execution_requires_live_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_analysis_work_execution_requires_live_identity BEFORE INSERT ON public.source_analysis_work_execution FOR EACH ROW EXECUTE FUNCTION public.source_analysis_work_execution_requires_live_identity();


--
-- Name: operation_source_work_hold source_analysis_work_hold_requires_current_attachment; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_analysis_work_hold_requires_current_attachment BEFORE INSERT OR UPDATE ON public.operation_source_work_hold FOR EACH ROW EXECUTE FUNCTION public.source_analysis_work_hold_requires_current_attachment();


--
-- Name: source_cleanup_explicit_retry source_cleanup_explicit_retry_binding_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_cleanup_explicit_retry_binding_immutable BEFORE UPDATE ON public.source_cleanup_explicit_retry FOR EACH ROW EXECUTE FUNCTION public.protect_source_cleanup_explicit_retry_binding();


--
-- Name: source_cleanup_explicit_retry_item source_cleanup_explicit_retry_item_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_cleanup_explicit_retry_item_immutable BEFORE DELETE OR UPDATE ON public.source_cleanup_explicit_retry_item FOR EACH ROW EXECUTE FUNCTION public.protect_source_cleanup_explicit_retry_item();


--
-- Name: source_cleanup_frontier_transfer_proof source_cleanup_frontier_transfer_proof_canonical; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_cleanup_frontier_transfer_proof_canonical BEFORE INSERT OR UPDATE ON public.source_cleanup_frontier_transfer_proof FOR EACH ROW EXECUTE FUNCTION public.validate_source_cleanup_frontier_transfer_proof();


--
-- Name: source_cleanup_frontier_transfer_proof source_cleanup_frontier_transfer_proof_consumed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER source_cleanup_frontier_transfer_proof_consumed AFTER INSERT ON public.source_cleanup_frontier_transfer_proof DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.finish_source_cleanup_frontier_transfer_proof();


--
-- Name: source_cleanup_recovery_item source_cleanup_recovery_item_coverage; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER source_cleanup_recovery_item_coverage AFTER INSERT OR DELETE OR UPDATE ON public.source_cleanup_recovery_item DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_source_cleanup_recovery_coverage();


--
-- Name: source_cleanup_recovery_item source_cleanup_recovery_item_protected; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_cleanup_recovery_item_protected BEFORE INSERT OR DELETE OR UPDATE ON public.source_cleanup_recovery_item FOR EACH ROW EXECUTE FUNCTION public.protect_source_cleanup_recovery_item();


--
-- Name: source_cleanup_recovery_state source_cleanup_recovery_state_coverage; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER source_cleanup_recovery_state_coverage AFTER INSERT OR DELETE OR UPDATE ON public.source_cleanup_recovery_state DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_source_cleanup_recovery_coverage();


--
-- Name: source_cleanup_recovery_state source_cleanup_recovery_state_protected; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_cleanup_recovery_state_protected BEFORE INSERT OR DELETE OR UPDATE ON public.source_cleanup_recovery_state FOR EACH ROW EXECUTE FUNCTION public.protect_source_cleanup_recovery_state();


--
-- Name: source_cleanup_explicit_retry source_cleanup_retry_frontier_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_cleanup_retry_frontier_immutable BEFORE UPDATE ON public.source_cleanup_explicit_retry FOR EACH ROW EXECUTE FUNCTION public.protect_source_cleanup_retry_frontier();


--
-- Name: source_cleanup_explicit_retry source_cleanup_retry_grant_frontier_coverage; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER source_cleanup_retry_grant_frontier_coverage AFTER INSERT OR DELETE OR UPDATE ON public.source_cleanup_explicit_retry DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_source_cleanup_recovery_coverage();


--
-- Name: source_cleanup_explicit_retry_resolution source_cleanup_retry_resolution_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_cleanup_retry_resolution_immutable BEFORE DELETE OR UPDATE ON public.source_cleanup_explicit_retry_resolution FOR EACH ROW EXECUTE FUNCTION public.protect_source_cleanup_retry_resolution();


--
-- Name: source_cleanup_root_abandonment source_cleanup_root_abandonment_capture; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_cleanup_root_abandonment_capture BEFORE INSERT ON public.source_cleanup_root_abandonment FOR EACH ROW EXECUTE FUNCTION public.capture_source_cleanup_root_abandonment();


--
-- Name: source_cleanup_root_abandonment source_cleanup_root_abandonment_immutable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_cleanup_root_abandonment_immutable BEFORE DELETE OR UPDATE ON public.source_cleanup_root_abandonment FOR EACH ROW EXECUTE FUNCTION public.reject_source_cleanup_root_abandonment_mutation();


--
-- Name: source_cleanup_root_abandonment source_cleanup_root_abandonment_retired; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER source_cleanup_root_abandonment_retired AFTER INSERT ON public.source_cleanup_root_abandonment DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_source_cleanup_root_abandonment_retired();


--
-- Name: source_location source_location_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_location_data_change AFTER INSERT OR DELETE OR UPDATE ON public.source_location FOR EACH ROW EXECUTE FUNCTION public.notify_source_location_data_change();


--
-- Name: source_root source_root_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_root_data_change AFTER INSERT OR DELETE OR UPDATE ON public.source_root FOR EACH ROW EXECUTE FUNCTION public.notify_source_root_data_change();


--
-- Name: source_work_variant_identity source_work_variant_identity_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_work_variant_identity_data_change AFTER INSERT OR DELETE OR UPDATE ON public.source_work_variant_identity FOR EACH ROW EXECUTE FUNCTION public.notify_source_work_variant_identity_data_change();


--
-- Name: source_work_variant_identity source_work_variant_identity_no_rekey; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_work_variant_identity_no_rekey BEFORE UPDATE ON public.source_work_variant_identity FOR EACH ROW EXECUTE FUNCTION public.prevent_source_work_variant_identity_rekey();


--
-- Name: source_work_variant_identity source_work_variant_identity_requires_live_identity; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER source_work_variant_identity_requires_live_identity BEFORE INSERT ON public.source_work_variant_identity FOR EACH ROW EXECUTE FUNCTION public.source_work_variant_identity_requires_live_identity();


--
-- Name: publication_ordinary_install_permit sync_ordinary_publication_install_endpoints; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER sync_ordinary_publication_install_endpoints AFTER INSERT OR DELETE ON public.publication_ordinary_install_permit FOR EACH ROW EXECUTE FUNCTION public.sync_publication_install_endpoints('ordinary');


--
-- Name: publication_prepared_install_permit sync_prepared_publication_install_endpoints; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER sync_prepared_publication_install_endpoints AFTER INSERT OR DELETE ON public.publication_prepared_install_permit FOR EACH ROW EXECUTE FUNCTION public.sync_publication_install_endpoints('prepared');


--
-- Name: track_artist track_artist_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER track_artist_data_change AFTER INSERT OR DELETE OR UPDATE ON public.track_artist FOR EACH ROW EXECUTE FUNCTION public.notify_track_artist_data_change();


--
-- Name: track_publication track_publication_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER track_publication_data_change AFTER INSERT OR DELETE OR UPDATE ON public.track_publication FOR EACH ROW EXECUTE FUNCTION public.notify_track_publication_data_change();


--
-- Name: track_source track_source_data_change; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER track_source_data_change AFTER INSERT OR DELETE OR UPDATE ON public.track_source FOR EACH ROW EXECUTE FUNCTION public.notify_track_source_data_change();


--
-- Name: artist_discography_checkpoint artist_discography_checkpoint_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.artist_discography_checkpoint
    ADD CONSTRAINT artist_discography_checkpoint_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id);


--
-- Name: artist_search_revision artist_search_revision_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.artist_search_revision
    ADD CONSTRAINT artist_search_revision_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.matching_run(id) ON DELETE CASCADE;


--
-- Name: cover_art_archive_image cover_art_archive_image_release_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.cover_art_archive_image
    ADD CONSTRAINT cover_art_archive_image_release_fkey FOREIGN KEY (release_mbid) REFERENCES public.cover_art_archive_release(release_mbid) ON DELETE CASCADE;


--
-- Name: cover_art_archive_release cover_art_archive_release_front_image_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.cover_art_archive_release
    ADD CONSTRAINT cover_art_archive_release_front_image_fkey FOREIGN KEY (release_mbid, front_image_id, front_image_mime) REFERENCES public.cover_art_archive_image(release_mbid, image_id, original_mime);


--
-- Name: cover_art_archive_resume cover_art_archive_resume_release_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.cover_art_archive_resume
    ADD CONSTRAINT cover_art_archive_resume_release_fkey FOREIGN KEY (release_mbid) REFERENCES public.cover_art_archive_release(release_mbid) ON DELETE CASCADE;


--
-- Name: cover_art_original_request_progress cover_art_original_request_progre_release_mbid_original_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.cover_art_original_request_progress
    ADD CONSTRAINT cover_art_original_request_progre_release_mbid_original_id_fkey FOREIGN KEY (release_mbid, original_id) REFERENCES public.cover_art_original_request_budget(release_mbid, original_id);


--
-- Name: cover_art_original_request_used_token cover_art_original_request_used_t_release_mbid_original_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.cover_art_original_request_used_token
    ADD CONSTRAINT cover_art_original_request_used_t_release_mbid_original_id_fkey FOREIGN KEY (release_mbid, original_id) REFERENCES public.cover_art_original_request_budget(release_mbid, original_id);


--
-- Name: incoming_group_member incoming_group_member_group_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_group_member
    ADD CONSTRAINT incoming_group_member_group_id_fkey FOREIGN KEY (group_id) REFERENCES public.incoming_group(id) ON DELETE CASCADE;


--
-- Name: incoming_group_member_location incoming_group_member_location_group_id_variant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_group_member_location
    ADD CONSTRAINT incoming_group_member_location_group_id_variant_id_fkey FOREIGN KEY (group_id, variant_id) REFERENCES public.incoming_group_member(group_id, variant_id) ON DELETE CASCADE;


--
-- Name: incoming_match_canonical_dependency incoming_match_canonical_depe_group_id_evaluation_revision_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_match_canonical_dependency
    ADD CONSTRAINT incoming_match_canonical_depe_group_id_evaluation_revision_fkey FOREIGN KEY (group_id, evaluation_revision) REFERENCES public.incoming_match_evaluation(group_id, evaluation_revision) ON DELETE CASCADE;


--
-- Name: incoming_match_evaluation_location incoming_match_evaluation_location_group_id_file_member_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_match_evaluation_location
    ADD CONSTRAINT incoming_match_evaluation_location_group_id_file_member_id_fkey FOREIGN KEY (group_id, file_member_id) REFERENCES public.incoming_match_evaluation_member(group_id, file_member_id) ON DELETE CASCADE;


--
-- Name: incoming_match_evaluation_member incoming_match_evaluation_member_group_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_match_evaluation_member
    ADD CONSTRAINT incoming_match_evaluation_member_group_id_fkey FOREIGN KEY (group_id) REFERENCES public.incoming_match_evaluation(group_id) ON DELETE CASCADE;


--
-- Name: incoming_match_evaluation incoming_match_evaluation_provider_id_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_match_evaluation
    ADD CONSTRAINT incoming_match_evaluation_provider_id_provider_source_id_fkey FOREIGN KEY (provider_id, provider_source_id) REFERENCES public.provider_source(provider_id, id) ON DELETE RESTRICT;


--
-- Name: incoming_matching_generation incoming_matching_generation_current_run_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.incoming_matching_generation
    ADD CONSTRAINT incoming_matching_generation_current_run_fk FOREIGN KEY (current_run_id) REFERENCES public.matching_run(id) ON DELETE SET NULL;


--
-- Name: library_recording_search_result library_recording_search_result_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.library_recording_search_result
    ADD CONSTRAINT library_recording_search_result_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.operation(id) ON DELETE CASCADE;


--
-- Name: library_recording_search_result library_recording_search_result_provider_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.library_recording_search_result
    ADD CONSTRAINT library_recording_search_result_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.provider(id);


--
-- Name: library_recording_search_result library_recording_search_result_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.library_recording_search_result
    ADD CONSTRAINT library_recording_search_result_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id);


--
-- Name: local_release local_release_primary_artist_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.local_release
    ADD CONSTRAINT local_release_primary_artist_id_fkey FOREIGN KEY (primary_artist_id) REFERENCES public.local_artist(id) ON DELETE RESTRICT;


--
-- Name: manual_matching_admission manual_matching_admission_lookup_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_admission
    ADD CONSTRAINT manual_matching_admission_lookup_operation_id_fkey FOREIGN KEY (lookup_operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: manual_matching_admission manual_matching_admission_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_admission
    ADD CONSTRAINT manual_matching_admission_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.matching_run(id) ON DELETE CASCADE;


--
-- Name: manual_matching_lookup_seal manual_matching_lookup_seal_lookup_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_lookup_seal
    ADD CONSTRAINT manual_matching_lookup_seal_lookup_operation_id_fkey FOREIGN KEY (lookup_operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: manual_matching_lookup_seal manual_matching_lookup_seal_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_lookup_seal
    ADD CONSTRAINT manual_matching_lookup_seal_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id) ON DELETE RESTRICT;


--
-- Name: manual_matching_lookup_seal manual_matching_lookup_seal_request_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_lookup_seal
    ADD CONSTRAINT manual_matching_lookup_seal_request_id_fkey FOREIGN KEY (request_id) REFERENCES public.manual_matching_admission(request_id) ON DELETE CASCADE;


--
-- Name: manual_matching_receipt manual_matching_receipt_local_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_receipt
    ADD CONSTRAINT manual_matching_receipt_local_release_id_fkey FOREIGN KEY (local_release_id) REFERENCES public.local_release(id) ON DELETE RESTRICT;


--
-- Name: manual_matching_receipt manual_matching_receipt_retired_operation_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_receipt
    ADD CONSTRAINT manual_matching_receipt_retired_operation_fkey FOREIGN KEY (retired_by_operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: manual_picker_search manual_picker_search_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_picker_search
    ADD CONSTRAINT manual_picker_search_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.operation(id) ON DELETE CASCADE;


--
-- Name: manual_picker_search manual_picker_search_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_picker_search
    ADD CONSTRAINT manual_picker_search_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id);


--
-- Name: manual_picker_search_result manual_picker_search_result_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_picker_search_result
    ADD CONSTRAINT manual_picker_search_result_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.manual_picker_search(operation_id) ON DELETE CASCADE;


--
-- Name: manual_picker_search_result manual_picker_search_result_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_picker_search_result
    ADD CONSTRAINT manual_picker_search_result_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id);


--
-- Name: manual_track_revision manual_track_revision_track_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_track_revision
    ADD CONSTRAINT manual_track_revision_track_id_fkey FOREIGN KEY (track_id) REFERENCES public.local_track(id) ON DELETE CASCADE;


--
-- Name: matching_acquisition_phase matching_acquisition_phase_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_acquisition_phase
    ADD CONSTRAINT matching_acquisition_phase_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.matching_acquisition(run_id) ON DELETE CASCADE;


--
-- Name: matching_acquisition matching_acquisition_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_acquisition
    ADD CONSTRAINT matching_acquisition_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.matching_run(id) ON DELETE CASCADE;


--
-- Name: matching_apply_receipt matching_apply_receipt_apply_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_apply_receipt
    ADD CONSTRAINT matching_apply_receipt_apply_operation_id_fkey FOREIGN KEY (apply_operation_id) REFERENCES public.matching_apply_request(apply_operation_id) ON DELETE RESTRICT;


--
-- Name: matching_apply_request matching_apply_request_apply_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_apply_request
    ADD CONSTRAINT matching_apply_request_apply_operation_id_fkey FOREIGN KEY (apply_operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: matching_apply_request matching_apply_request_parent_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_apply_request
    ADD CONSTRAINT matching_apply_request_parent_run_id_fkey FOREIGN KEY (parent_run_id) REFERENCES public.matching_run(id) ON DELETE RESTRICT;


--
-- Name: matching_delivery matching_delivery_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_delivery
    ADD CONSTRAINT matching_delivery_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.matching_run(id) ON DELETE CASCADE;


--
-- Name: matching_fallback_request_registration matching_fallback_request_registration_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_request_registration
    ADD CONSTRAINT matching_fallback_request_registration_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id) ON DELETE RESTRICT;


--
-- Name: matching_fallback_request_registration matching_fallback_request_registration_request_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_request_registration
    ADD CONSTRAINT matching_fallback_request_registration_request_id_fkey FOREIGN KEY (request_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: matching_fallback_request_registration matching_fallback_request_registration_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_request_registration
    ADD CONSTRAINT matching_fallback_request_registration_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.matching_run(id) ON DELETE CASCADE;


--
-- Name: matching_fallback_request_registration matching_fallback_request_registration_run_id_request_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_request_registration
    ADD CONSTRAINT matching_fallback_request_registration_run_id_request_id_fkey FOREIGN KEY (run_id, request_id) REFERENCES public.matching_provider_dependency(parent_run_id, request_id) DEFERRABLE INITIALLY DEFERRED;


--
-- Name: matching_fallback_search_receipt matching_fallback_search_receipt_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_search_receipt
    ADD CONSTRAINT matching_fallback_search_receipt_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id) ON DELETE RESTRICT;


--
-- Name: matching_fallback_search_receipt matching_fallback_search_receipt_request_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_search_receipt
    ADD CONSTRAINT matching_fallback_search_receipt_request_id_fkey FOREIGN KEY (request_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: matching_fallback_search_receipt matching_fallback_search_receipt_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_search_receipt
    ADD CONSTRAINT matching_fallback_search_receipt_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.matching_run(id) ON DELETE CASCADE;


--
-- Name: matching_fallback_search_receipt matching_fallback_search_receipt_run_id_request_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_search_receipt
    ADD CONSTRAINT matching_fallback_search_receipt_run_id_request_id_fkey FOREIGN KEY (run_id, request_id) REFERENCES public.matching_provider_dependency(parent_run_id, request_id) ON DELETE CASCADE;


--
-- Name: matching_fallback_stage_fact matching_fallback_stage_fact_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_fallback_stage_fact
    ADD CONSTRAINT matching_fallback_stage_fact_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.matching_run(id) ON DELETE CASCADE;


--
-- Name: matching_local_recheck_handoff matching_local_recheck_handoff_recheck_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck_handoff
    ADD CONSTRAINT matching_local_recheck_handoff_recheck_id_fkey FOREIGN KEY (recheck_id) REFERENCES public.matching_local_recheck(id) ON DELETE CASCADE;


--
-- Name: matching_local_recheck matching_local_recheck_local_apply_operation_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck
    ADD CONSTRAINT matching_local_recheck_local_apply_operation_fk FOREIGN KEY (local_apply_operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: matching_local_recheck_publication matching_local_recheck_publication_operation_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck_publication
    ADD CONSTRAINT matching_local_recheck_publication_operation_fk FOREIGN KEY (operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: matching_local_recheck_publication matching_local_recheck_publication_position_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck_publication
    ADD CONSTRAINT matching_local_recheck_publication_position_fk FOREIGN KEY (position_id) REFERENCES public.release_track(id) ON DELETE RESTRICT;


--
-- Name: matching_local_recheck_publication matching_local_recheck_publication_recheck_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck_publication
    ADD CONSTRAINT matching_local_recheck_publication_recheck_fk FOREIGN KEY (recheck_id) REFERENCES public.matching_local_recheck(id) ON DELETE CASCADE;


--
-- Name: matching_local_recheck_source matching_local_recheck_source_recheck_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck_source
    ADD CONSTRAINT matching_local_recheck_source_recheck_fk FOREIGN KEY (recheck_id) REFERENCES public.matching_local_recheck(id) ON DELETE CASCADE;


--
-- Name: matching_local_recheck_source matching_local_recheck_source_root_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_local_recheck_source
    ADD CONSTRAINT matching_local_recheck_source_root_fk FOREIGN KEY (source_root_id) REFERENCES public.source_root(id) ON DELETE RESTRICT;


--
-- Name: matching_provider_dependency matching_provider_dependency_parent_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_provider_dependency
    ADD CONSTRAINT matching_provider_dependency_parent_run_id_fkey FOREIGN KEY (parent_run_id) REFERENCES public.matching_run(id) ON DELETE CASCADE;


--
-- Name: matching_provider_dependency matching_provider_dependency_request_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_provider_dependency
    ADD CONSTRAINT matching_provider_dependency_request_id_fkey FOREIGN KEY (request_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: matching_run matching_run_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_run
    ADD CONSTRAINT matching_run_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.operation(id) ON DELETE CASCADE;


--
-- Name: matching_run matching_run_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_run
    ADD CONSTRAINT matching_run_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id) ON DELETE RESTRICT;


--
-- Name: matching_run_retirement_authorization matching_run_retirement_authorization_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_run_retirement_authorization
    ADD CONSTRAINT matching_run_retirement_authorization_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.matching_run(id) ON DELETE CASCADE;


--
-- Name: matching_run_target matching_run_target_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_run_target
    ADD CONSTRAINT matching_run_target_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.matching_run(id) ON DELETE CASCADE;


--
-- Name: media_fingerprint_result media_fingerprint_result_source_sha256_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_fingerprint_result
    ADD CONSTRAINT media_fingerprint_result_source_sha256_fkey FOREIGN KEY (source_sha256) REFERENCES public.media_variant(source_sha256) ON DELETE RESTRICT;


--
-- Name: media_probe_cache media_probe_cache_result_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_probe_cache
    ADD CONSTRAINT media_probe_cache_result_id_fkey FOREIGN KEY (result_id) REFERENCES public.media_variant(id) ON DELETE RESTRICT;


--
-- Name: media_probe_cache media_probe_cache_source_sha256_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_probe_cache
    ADD CONSTRAINT media_probe_cache_source_sha256_fkey FOREIGN KEY (source_sha256) REFERENCES public.media_variant(source_sha256) ON DELETE RESTRICT;


--
-- Name: musicbrainz_accepted_alias musicbrainz_accepted_alias_provider_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_accepted_alias
    ADD CONSTRAINT musicbrainz_accepted_alias_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.provider(id) ON DELETE CASCADE;


--
-- Name: musicbrainz_accepted_alias musicbrainz_alias_old_retired_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_accepted_alias
    ADD CONSTRAINT musicbrainz_alias_old_retired_fk FOREIGN KEY (provider_id, entity_kind, old_provider_key, old_bindable) REFERENCES public.musicbrainz_binding_eligibility(provider_id, entity_kind, provider_key, bindable);


--
-- Name: musicbrainz_accepted_alias musicbrainz_alias_target_eligible_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_accepted_alias
    ADD CONSTRAINT musicbrainz_alias_target_eligible_fk FOREIGN KEY (provider_id, entity_kind, target_provider_key, target_bindable) REFERENCES public.musicbrainz_binding_eligibility(provider_id, entity_kind, provider_key, bindable);


--
-- Name: provider_local_artist musicbrainz_artist_binding_eligible_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_artist
    ADD CONSTRAINT musicbrainz_artist_binding_eligible_fk FOREIGN KEY (provider_id, binding_entity_kind, binding_provider_key, binding_requires_live) REFERENCES public.musicbrainz_binding_eligibility(provider_id, entity_kind, provider_key, bindable);


--
-- Name: musicbrainz_binding_eligibility musicbrainz_binding_eligibility_provider_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_binding_eligibility
    ADD CONSTRAINT musicbrainz_binding_eligibility_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.provider(id) ON DELETE CASCADE;


--
-- Name: musicbrainz_lookup_issue musicbrainz_lookup_issue_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_lookup_issue
    ADD CONSTRAINT musicbrainz_lookup_issue_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id) ON DELETE CASCADE;


--
-- Name: musicbrainz_manual_entity_receipt musicbrainz_manual_entity_receipt_provider_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_manual_entity_receipt
    ADD CONSTRAINT musicbrainz_manual_entity_receipt_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.provider(id) ON DELETE CASCADE;


--
-- Name: musicbrainz_manual_release_receipt musicbrainz_manual_release_receipt_provider_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_manual_release_receipt
    ADD CONSTRAINT musicbrainz_manual_release_receipt_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.provider(id) ON DELETE CASCADE;


--
-- Name: musicbrainz_manual_release_receipt musicbrainz_manual_release_receipt_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_manual_release_receipt
    ADD CONSTRAINT musicbrainz_manual_release_receipt_source_id_fkey FOREIGN KEY (source_id) REFERENCES public.provider_source(id) ON DELETE CASCADE;


--
-- Name: provider_local_recording musicbrainz_recording_binding_eligible_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_recording
    ADD CONSTRAINT musicbrainz_recording_binding_eligible_fk FOREIGN KEY (provider_id, binding_entity_kind, binding_provider_key, binding_requires_live) REFERENCES public.musicbrainz_binding_eligibility(provider_id, entity_kind, provider_key, bindable);


--
-- Name: provider_local_release musicbrainz_release_binding_eligible_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_release
    ADD CONSTRAINT musicbrainz_release_binding_eligible_fk FOREIGN KEY (provider_id, binding_entity_kind, binding_provider_key, binding_requires_live) REFERENCES public.musicbrainz_binding_eligibility(provider_id, entity_kind, provider_key, bindable);


--
-- Name: musicbrainz_binding_eligibility musicbrainz_retired_identity_alias_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.musicbrainz_binding_eligibility
    ADD CONSTRAINT musicbrainz_retired_identity_alias_fk FOREIGN KEY (provider_id, entity_kind, retired_mbid) REFERENCES public.musicbrainz_accepted_alias(provider_id, entity_kind, old_mbid);


--
-- Name: provider_local_track musicbrainz_track_binding_eligible_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_track
    ADD CONSTRAINT musicbrainz_track_binding_eligible_fk FOREIGN KEY (provider_id, binding_entity_kind, binding_provider_key, binding_requires_live) REFERENCES public.musicbrainz_binding_eligibility(provider_id, entity_kind, provider_key, bindable);


--
-- Name: obsolete_publication_output_cleanup obsolete_publication_output_cleanup_claim_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.obsolete_publication_output_cleanup
    ADD CONSTRAINT obsolete_publication_output_cleanup_claim_fkey FOREIGN KEY (namespace_claim_id, epoch, position_id, relative_path, claim_node_kind) REFERENCES public.publication_namespace_claim(id, epoch, owner_position_id, relative_path, node_kind) ON DELETE RESTRICT;


--
-- Name: obsolete_publication_output_cleanup obsolete_publication_output_cleanup_epoch_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.obsolete_publication_output_cleanup
    ADD CONSTRAINT obsolete_publication_output_cleanup_epoch_fkey FOREIGN KEY (epoch) REFERENCES public.publication_namespace_state(output_epoch) ON DELETE RESTRICT;


--
-- Name: obsolete_publication_output_cleanup obsolete_publication_output_cleanup_operation_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.obsolete_publication_output_cleanup
    ADD CONSTRAINT obsolete_publication_output_cleanup_operation_fkey FOREIGN KEY (operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: obsolete_publication_output_cleanup obsolete_publication_output_cleanup_position_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.obsolete_publication_output_cleanup
    ADD CONSTRAINT obsolete_publication_output_cleanup_position_fkey FOREIGN KEY (position_id) REFERENCES public.release_track(id) ON DELETE RESTRICT;


--
-- Name: obsolete_publication_output_cleanup obsolete_publication_output_cleanup_reservation_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.obsolete_publication_output_cleanup
    ADD CONSTRAINT obsolete_publication_output_cleanup_reservation_fkey FOREIGN KEY (namespace_claim_id, position_id, generation) REFERENCES public.publication_namespace_reservation(namespace_claim_id, position_id, generation) ON DELETE RESTRICT;


--
-- Name: operation_delivery_diagnostic operation_delivery_diagnostic_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation_delivery_diagnostic
    ADD CONSTRAINT operation_delivery_diagnostic_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.operation(id) ON DELETE CASCADE;


--
-- Name: operation operation_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation
    ADD CONSTRAINT operation_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id) ON DELETE RESTRICT;


--
-- Name: operation_source_work_hold operation_source_work_hold_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation_source_work_hold
    ADD CONSTRAINT operation_source_work_hold_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: operation_source_work_hold operation_source_work_hold_work_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation_source_work_hold
    ADD CONSTRAINT operation_source_work_hold_work_id_fkey FOREIGN KEY (work_id) REFERENCES public.source_analysis_work(id) ON DELETE RESTRICT;


--
-- Name: operation operation_target_installation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation
    ADD CONSTRAINT operation_target_installation_id_fkey FOREIGN KEY (target_installation_id) REFERENCES public.tool_installation(id) ON DELETE SET NULL;


--
-- Name: operation operation_target_source_location_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation
    ADD CONSTRAINT operation_target_source_location_id_fkey FOREIGN KEY (target_source_location_id) REFERENCES public.source_location(id) ON DELETE SET NULL;


--
-- Name: operation operation_target_source_root_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation
    ADD CONSTRAINT operation_target_source_root_id_fkey FOREIGN KEY (target_source_root_id) REFERENCES public.source_root(id) ON DELETE SET NULL;


--
-- Name: operation operation_target_work_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation
    ADD CONSTRAINT operation_target_work_id_fkey FOREIGN KEY (target_work_id) REFERENCES public.source_analysis_work(id) ON DELETE SET NULL;


--
-- Name: operation_tool_read_hold operation_tool_read_hold_installation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation_tool_read_hold
    ADD CONSTRAINT operation_tool_read_hold_installation_id_fkey FOREIGN KEY (installation_id) REFERENCES public.tool_installation(id) ON DELETE RESTRICT;


--
-- Name: operation_tool_read_hold operation_tool_read_hold_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.operation_tool_read_hold
    ADD CONSTRAINT operation_tool_read_hold_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: position_source_authority position_source_authority_position_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.position_source_authority
    ADD CONSTRAINT position_source_authority_position_id_fkey FOREIGN KEY (position_id) REFERENCES public.release_track(id) ON DELETE CASCADE;


--
-- Name: provider_artist_card_delivery provider_artist_card_delivery_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_artist_card_delivery
    ADD CONSTRAINT provider_artist_card_delivery_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id) ON DELETE CASCADE;


--
-- Name: provider_artist_discography_lease provider_artist_discography_lease_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_artist_discography_lease
    ADD CONSTRAINT provider_artist_discography_lease_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id) ON DELETE CASCADE;


--
-- Name: provider_artist_discography provider_artist_discography_provider_id_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_artist_discography
    ADD CONSTRAINT provider_artist_discography_provider_id_provider_source_id_fkey FOREIGN KEY (provider_id, provider_source_id) REFERENCES public.provider_source(provider_id, id) ON DELETE CASCADE;


--
-- Name: provider_artist provider_artist_provider_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_artist
    ADD CONSTRAINT provider_artist_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.provider(id) ON DELETE RESTRICT;


--
-- Name: provider_local_artist provider_local_artist_local_artist_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_artist
    ADD CONSTRAINT provider_local_artist_local_artist_id_fkey FOREIGN KEY (local_artist_id) REFERENCES public.local_artist(id) ON DELETE RESTRICT;


--
-- Name: provider_local_artist provider_local_artist_provider_id_provider_artist_id_bindi_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_artist
    ADD CONSTRAINT provider_local_artist_provider_id_provider_artist_id_bindi_fkey FOREIGN KEY (provider_id, provider_artist_id, binding_provider_key) REFERENCES public.provider_artist(provider_id, id, binding_provider_key) ON UPDATE CASCADE;


--
-- Name: provider_local_artist provider_local_artist_provider_id_provider_artist_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_artist
    ADD CONSTRAINT provider_local_artist_provider_id_provider_artist_id_fkey FOREIGN KEY (provider_id, provider_artist_id) REFERENCES public.provider_artist(provider_id, id) ON DELETE RESTRICT;


--
-- Name: provider_local_recording provider_local_recording_local_recording_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_recording
    ADD CONSTRAINT provider_local_recording_local_recording_id_fkey FOREIGN KEY (local_recording_id) REFERENCES public.local_recording(id) ON DELETE RESTRICT;


--
-- Name: provider_local_recording provider_local_recording_provider_id_provider_recording_i_fkey1; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_recording
    ADD CONSTRAINT provider_local_recording_provider_id_provider_recording_i_fkey1 FOREIGN KEY (provider_id, provider_recording_id, binding_provider_key) REFERENCES public.provider_recording(provider_id, id, binding_provider_key) ON UPDATE CASCADE;


--
-- Name: provider_local_recording provider_local_recording_provider_id_provider_recording_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_recording
    ADD CONSTRAINT provider_local_recording_provider_id_provider_recording_id_fkey FOREIGN KEY (provider_id, provider_recording_id) REFERENCES public.provider_recording(provider_id, id) ON DELETE RESTRICT;


--
-- Name: provider_local_release provider_local_release_local_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_release
    ADD CONSTRAINT provider_local_release_local_release_id_fkey FOREIGN KEY (local_release_id) REFERENCES public.local_release(id) ON DELETE RESTRICT;


--
-- Name: provider_local_release provider_local_release_provider_id_provider_release_id_bin_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_release
    ADD CONSTRAINT provider_local_release_provider_id_provider_release_id_bin_fkey FOREIGN KEY (provider_id, provider_release_id, binding_provider_key) REFERENCES public.provider_release(provider_id, id, binding_provider_key) ON UPDATE CASCADE;


--
-- Name: provider_local_release provider_local_release_provider_id_provider_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_release
    ADD CONSTRAINT provider_local_release_provider_id_provider_release_id_fkey FOREIGN KEY (provider_id, provider_release_id) REFERENCES public.provider_release(provider_id, id) ON DELETE RESTRICT;


--
-- Name: provider_local_track provider_local_track_local_track_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_track
    ADD CONSTRAINT provider_local_track_local_track_id_fkey FOREIGN KEY (local_track_id) REFERENCES public.local_track(id) ON DELETE RESTRICT;


--
-- Name: provider_local_track provider_local_track_provider_id_binding_release_id_bindin_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_track
    ADD CONSTRAINT provider_local_track_provider_id_binding_release_id_bindin_fkey FOREIGN KEY (provider_id, binding_release_id, binding_provider_key) REFERENCES public.provider_release(provider_id, id, binding_provider_key) ON UPDATE CASCADE;


--
-- Name: provider_local_track provider_local_track_provider_id_provider_track_id_binding_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_track
    ADD CONSTRAINT provider_local_track_provider_id_provider_track_id_binding_fkey FOREIGN KEY (provider_id, provider_track_id, binding_release_id) REFERENCES public.provider_release_track(provider_id, id, release_id) ON UPDATE CASCADE;


--
-- Name: provider_local_track provider_local_track_provider_id_provider_track_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_local_track
    ADD CONSTRAINT provider_local_track_provider_id_provider_track_id_fkey FOREIGN KEY (provider_id, provider_track_id) REFERENCES public.provider_release_track(provider_id, id) ON DELETE RESTRICT;


--
-- Name: provider_musicbrainz_enrichment provider_musicbrainz_enrichment_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_musicbrainz_enrichment
    ADD CONSTRAINT provider_musicbrainz_enrichment_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id) ON DELETE CASCADE;


--
-- Name: provider_musicbrainz_ttl_cooldown provider_musicbrainz_ttl_cooldown_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_musicbrainz_ttl_cooldown
    ADD CONSTRAINT provider_musicbrainz_ttl_cooldown_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id) ON DELETE CASCADE;


--
-- Name: provider_recording provider_recording_provider_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_recording
    ADD CONSTRAINT provider_recording_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.provider(id) ON DELETE RESTRICT;


--
-- Name: provider_release_artist_credit provider_release_artist_credit_artist_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release_artist_credit
    ADD CONSTRAINT provider_release_artist_credit_artist_id_fkey FOREIGN KEY (artist_id) REFERENCES public.provider_artist(id) ON DELETE RESTRICT;


--
-- Name: provider_release_artist_credit provider_release_artist_credit_provider_id_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release_artist_credit
    ADD CONSTRAINT provider_release_artist_credit_provider_id_release_id_fkey FOREIGN KEY (provider_id, release_id) REFERENCES public.provider_release(provider_id, id) ON DELETE RESTRICT;


--
-- Name: provider_release provider_release_provider_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release
    ADD CONSTRAINT provider_release_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.provider(id) ON DELETE RESTRICT;


--
-- Name: provider_release_track provider_release_track_provider_id_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release_track
    ADD CONSTRAINT provider_release_track_provider_id_release_id_fkey FOREIGN KEY (provider_id, release_id) REFERENCES public.provider_release(provider_id, id) ON DELETE RESTRICT;


--
-- Name: provider_release_track provider_release_track_recording_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_release_track
    ADD CONSTRAINT provider_release_track_recording_id_fkey FOREIGN KEY (recording_id) REFERENCES public.provider_recording(id) ON DELETE RESTRICT;


--
-- Name: provider_response_cache provider_response_cache_provider_id_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_response_cache
    ADD CONSTRAINT provider_response_cache_provider_id_provider_source_id_fkey FOREIGN KEY (provider_id, provider_source_id) REFERENCES public.provider_source(provider_id, id) ON DELETE CASCADE;


--
-- Name: provider_source_entity_change provider_source_entity_change_provider_source_id_entity_ki_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source_entity_change
    ADD CONSTRAINT provider_source_entity_change_provider_source_id_entity_ki_fkey FOREIGN KEY (provider_source_id, entity_kind, provider_key) REFERENCES public.provider_source_entity(provider_source_id, entity_kind, provider_key) ON DELETE CASCADE;


--
-- Name: provider_source_entity provider_source_entity_provider_id_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source_entity
    ADD CONSTRAINT provider_source_entity_provider_id_provider_source_id_fkey FOREIGN KEY (provider_id, provider_source_id) REFERENCES public.provider_source(provider_id, id) ON DELETE CASCADE;


--
-- Name: provider_source provider_source_provider_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source
    ADD CONSTRAINT provider_source_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.provider(id) ON DELETE RESTRICT;


--
-- Name: provider_source_release_artist_credit provider_source_release_artis_provider_id_provider_source__fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source_release_artist_credit
    ADD CONSTRAINT provider_source_release_artis_provider_id_provider_source__fkey FOREIGN KEY (provider_id, provider_source_id) REFERENCES public.provider_source(provider_id, id) ON DELETE CASCADE;


--
-- Name: provider_source_release_artist_credit provider_source_release_artist_cred_provider_id_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source_release_artist_credit
    ADD CONSTRAINT provider_source_release_artist_cred_provider_id_release_id_fkey FOREIGN KEY (provider_id, release_id) REFERENCES public.provider_release(provider_id, id) ON DELETE RESTRICT;


--
-- Name: provider_source_release_artist_credit provider_source_release_artist_credi_provider_id_artist_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source_release_artist_credit
    ADD CONSTRAINT provider_source_release_artist_credi_provider_id_artist_id_fkey FOREIGN KEY (provider_id, artist_id) REFERENCES public.provider_artist(provider_id, id) ON DELETE RESTRICT;


--
-- Name: provider_source_release_track provider_source_release_track_provider_id_provider_source__fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source_release_track
    ADD CONSTRAINT provider_source_release_track_provider_id_provider_source__fkey FOREIGN KEY (provider_id, provider_source_id) REFERENCES public.provider_source(provider_id, id) ON DELETE CASCADE;


--
-- Name: provider_source_release_track provider_source_release_track_provider_id_recording_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source_release_track
    ADD CONSTRAINT provider_source_release_track_provider_id_recording_id_fkey FOREIGN KEY (provider_id, recording_id) REFERENCES public.provider_recording(provider_id, id) ON DELETE RESTRICT;


--
-- Name: provider_source_release_track provider_source_release_track_provider_id_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source_release_track
    ADD CONSTRAINT provider_source_release_track_provider_id_release_id_fkey FOREIGN KEY (provider_id, release_id) REFERENCES public.provider_release(provider_id, id) ON DELETE RESTRICT;


--
-- Name: provider_source_release_track provider_source_release_track_provider_id_track_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.provider_source_release_track
    ADD CONSTRAINT provider_source_release_track_provider_id_track_id_fkey FOREIGN KEY (provider_id, track_id) REFERENCES public.provider_release_track(provider_id, id) ON DELETE RESTRICT;


--
-- Name: publication_attempt_cover_input publication_attempt_cover_input_attempt_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_attempt_cover_input
    ADD CONSTRAINT publication_attempt_cover_input_attempt_fkey FOREIGN KEY (operation_id, position_id) REFERENCES public.track_publication_attempt(operation_id, position_id) ON DELETE CASCADE;


--
-- Name: publication_attempt_cover_input publication_attempt_cover_input_cover_derivative_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_attempt_cover_input
    ADD CONSTRAINT publication_attempt_cover_input_cover_derivative_fkey FOREIGN KEY (image_sha256, cover_transform_version) REFERENCES public.publication_cover_derivative(original_sha256, transform_version);


--
-- Name: publication_attempt_cover_input publication_attempt_cover_input_release_position_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_attempt_cover_input
    ADD CONSTRAINT publication_attempt_cover_input_release_position_fkey FOREIGN KEY (position_id, release_id) REFERENCES public.release_track(id, release_id) ON DELETE RESTRICT;


--
-- Name: publication_automatic_album_legacy_position publication_automatic_album__apply_operation_id_album_del_fkey1; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album_legacy_position
    ADD CONSTRAINT publication_automatic_album__apply_operation_id_album_del_fkey1 FOREIGN KEY (apply_operation_id, album_delivery) REFERENCES public.publication_automatic_album(apply_operation_id, album_delivery) ON UPDATE CASCADE ON DELETE CASCADE;


--
-- Name: publication_automatic_album_cover_demand publication_automatic_album_c_apply_operation_id_album_del_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album_cover_demand
    ADD CONSTRAINT publication_automatic_album_c_apply_operation_id_album_del_fkey FOREIGN KEY (apply_operation_id, album_delivery) REFERENCES public.publication_automatic_album(apply_operation_id, album_delivery) ON UPDATE CASCADE ON DELETE CASCADE;


--
-- Name: publication_automatic_album_lyrics_demand publication_automatic_album_l_apply_operation_id_album_del_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album_lyrics_demand
    ADD CONSTRAINT publication_automatic_album_l_apply_operation_id_album_del_fkey FOREIGN KEY (apply_operation_id, album_delivery) REFERENCES public.publication_automatic_album(apply_operation_id, album_delivery) ON UPDATE CASCADE ON DELETE CASCADE;


--
-- Name: publication_automatic_album publication_automatic_album_local_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album
    ADD CONSTRAINT publication_automatic_album_local_operation_id_fkey FOREIGN KEY (local_operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: publication_automatic_album publication_automatic_album_local_receipt_request_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album
    ADD CONSTRAINT publication_automatic_album_local_receipt_request_id_fkey FOREIGN KEY (local_receipt_request_id) REFERENCES public.local_matching_receipt(request_id) ON DELETE RESTRICT;


--
-- Name: publication_automatic_album publication_automatic_album_manual_receipt_request_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album
    ADD CONSTRAINT publication_automatic_album_manual_receipt_request_id_fkey FOREIGN KEY (manual_receipt_request_id) REFERENCES public.manual_matching_receipt(request_id) ON DELETE RESTRICT;


--
-- Name: publication_automatic_album_position publication_automatic_album_position_apply_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album_position
    ADD CONSTRAINT publication_automatic_album_position_apply_operation_id_fkey FOREIGN KEY (apply_operation_id) REFERENCES public.publication_automatic_album(apply_operation_id) ON DELETE CASCADE;


--
-- Name: publication_automatic_album publication_automatic_album_receipt_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_automatic_album
    ADD CONSTRAINT publication_automatic_album_receipt_operation_id_fkey FOREIGN KEY (receipt_operation_id) REFERENCES public.matching_apply_receipt(apply_operation_id) ON DELETE RESTRICT;


--
-- Name: publication_execution_claim publication_execution_claim_operation_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_execution_claim
    ADD CONSTRAINT publication_execution_claim_operation_fkey FOREIGN KEY (operation_id, application_attempt, river_job_id) REFERENCES public.operation(id, attempt, river_job_id) ON DELETE RESTRICT;


--
-- Name: publication_first_lyrics_result publication_first_lyrics_result_position_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_first_lyrics_result
    ADD CONSTRAINT publication_first_lyrics_result_position_id_fkey FOREIGN KEY (position_id) REFERENCES public.release_track(id) ON DELETE CASCADE;


--
-- Name: publication_manual_lyrics_receipt publication_manual_lyrics_receipt_position_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_manual_lyrics_receipt
    ADD CONSTRAINT publication_manual_lyrics_receipt_position_fkey FOREIGN KEY (position_id) REFERENCES public.release_track(id) ON DELETE RESTRICT;


--
-- Name: publication_namespace_claim publication_namespace_claim_owner_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_namespace_claim
    ADD CONSTRAINT publication_namespace_claim_owner_fkey FOREIGN KEY (owner_position_id) REFERENCES public.release_track(id) ON DELETE RESTRICT;


--
-- Name: publication_namespace_reservation publication_namespace_reservation_claim_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_namespace_reservation
    ADD CONSTRAINT publication_namespace_reservation_claim_fkey FOREIGN KEY (namespace_claim_id) REFERENCES public.publication_namespace_claim(id) ON DELETE RESTRICT;


--
-- Name: publication_namespace_reservation publication_namespace_reservation_position_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_namespace_reservation
    ADD CONSTRAINT publication_namespace_reservation_position_fkey FOREIGN KEY (position_id) REFERENCES public.release_track(id) ON DELETE RESTRICT;


--
-- Name: publication_ordinary_install_permit publication_ordinary_install_permit_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_ordinary_install_permit
    ADD CONSTRAINT publication_ordinary_install_permit_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.track_publication_attempt(operation_id);


--
-- Name: publication_owner_revision publication_owner_revision_position_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_owner_revision
    ADD CONSTRAINT publication_owner_revision_position_id_fkey FOREIGN KEY (position_id) REFERENCES public.release_track(id) ON DELETE CASCADE;


--
-- Name: publication_prepared_install_permit publication_prepared_install_permit_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_prepared_install_permit
    ADD CONSTRAINT publication_prepared_install_permit_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.track_publication_attempt(operation_id);


--
-- Name: publication_reconciliation_dirty_scope publication_reconciliation_dirty__output_epoch_position_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_reconciliation_dirty_scope
    ADD CONSTRAINT publication_reconciliation_dirty__output_epoch_position_id_fkey FOREIGN KEY (output_epoch, position_id) REFERENCES public.publication_reconciliation_request(output_epoch, position_id) ON DELETE CASCADE;


--
-- Name: publication_reconciliation_request publication_reconciliation_request_position_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_reconciliation_request
    ADD CONSTRAINT publication_reconciliation_request_position_id_fkey FOREIGN KEY (position_id) REFERENCES public.release_track(id);


--
-- Name: publication_source_cleanup_hold_wait publication_source_cleanup_hold_wait_origin_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_cleanup_hold_wait
    ADD CONSTRAINT publication_source_cleanup_hold_wait_origin_id_fkey FOREIGN KEY (origin_id) REFERENCES public.publication_source_cleanup_request(originating_operation_id) ON DELETE CASCADE;


--
-- Name: publication_source_cleanup_request publication_source_cleanup_reques_originating_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_cleanup_request
    ADD CONSTRAINT publication_source_cleanup_reques_originating_operation_id_fkey FOREIGN KEY (originating_operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: publication_source_cleanup_request publication_source_cleanup_request_position_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_cleanup_request
    ADD CONSTRAINT publication_source_cleanup_request_position_id_fkey FOREIGN KEY (position_id) REFERENCES public.release_track(id) ON DELETE CASCADE;


--
-- Name: publication_source_hold publication_source_hold_attempt_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_hold
    ADD CONSTRAINT publication_source_hold_attempt_fkey FOREIGN KEY (operation_id, epoch) REFERENCES public.track_publication_attempt(operation_id, epoch) ON DELETE RESTRICT;


--
-- Name: publication_source_hold publication_source_hold_location_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_hold
    ADD CONSTRAINT publication_source_hold_location_fkey FOREIGN KEY (source_location_id) REFERENCES public.source_location(id) ON DELETE RESTRICT;


--
-- Name: publication_source_hold publication_source_hold_operation_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_hold
    ADD CONSTRAINT publication_source_hold_operation_fkey FOREIGN KEY (operation_id, application_attempt, river_job_id) REFERENCES public.operation(id, attempt, river_job_id) ON DELETE RESTRICT;


--
-- Name: publication_source_hold publication_source_hold_receipt_pin_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_hold
    ADD CONSTRAINT publication_source_hold_receipt_pin_fkey FOREIGN KEY (receipt_track_source_id, receipt_track_id, media_variant_id, receipt_compatible) REFERENCES public.track_source(id, track_id, media_variant_id, compatible) ON UPDATE RESTRICT ON DELETE RESTRICT;


--
-- Name: publication_source_hold publication_source_hold_root_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_hold
    ADD CONSTRAINT publication_source_hold_root_fkey FOREIGN KEY (source_root_id) REFERENCES public.source_root(id) ON DELETE RESTRICT;


--
-- Name: publication_source_hold publication_source_hold_variant_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_hold
    ADD CONSTRAINT publication_source_hold_variant_fkey FOREIGN KEY (media_variant_id) REFERENCES public.media_variant(id) ON DELETE RESTRICT;


--
-- Name: publication_source_hold publication_source_hold_work_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.publication_source_hold
    ADD CONSTRAINT publication_source_hold_work_fkey FOREIGN KEY (work_id) REFERENCES public.source_analysis_work(id) ON DELETE RESTRICT;


--
-- Name: recording_artist recording_artist_artist_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.recording_artist
    ADD CONSTRAINT recording_artist_artist_id_fkey FOREIGN KEY (artist_id) REFERENCES public.local_artist(id) ON DELETE RESTRICT;


--
-- Name: recording_artist recording_artist_recording_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.recording_artist
    ADD CONSTRAINT recording_artist_recording_id_fkey FOREIGN KEY (recording_id) REFERENCES public.local_recording(id) ON DELETE CASCADE;


--
-- Name: release_artist release_artist_artist_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_artist
    ADD CONSTRAINT release_artist_artist_id_fkey FOREIGN KEY (artist_id) REFERENCES public.local_artist(id) ON DELETE RESTRICT;


--
-- Name: release_artist release_artist_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_artist
    ADD CONSTRAINT release_artist_release_id_fkey FOREIGN KEY (release_id) REFERENCES public.local_release(id) ON DELETE RESTRICT;


--
-- Name: release_medium release_medium_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_medium
    ADD CONSTRAINT release_medium_release_id_fkey FOREIGN KEY (release_id) REFERENCES public.local_release(id) ON DELETE RESTRICT;


--
-- Name: release_publication_cover release_publication_cover_release_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_publication_cover
    ADD CONSTRAINT release_publication_cover_release_fkey FOREIGN KEY (release_id) REFERENCES public.local_release(id) ON DELETE RESTRICT;


--
-- Name: release_track release_track_medium_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_track
    ADD CONSTRAINT release_track_medium_fk FOREIGN KEY (release_id, medium) REFERENCES public.release_medium(release_id, medium);


--
-- Name: release_track release_track_primary_artist_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_track
    ADD CONSTRAINT release_track_primary_artist_id_fkey FOREIGN KEY (primary_artist_id) REFERENCES public.local_artist(id) ON DELETE RESTRICT;


--
-- Name: release_track release_track_recording_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_track
    ADD CONSTRAINT release_track_recording_id_fkey FOREIGN KEY (recording_id) REFERENCES public.local_recording(id) ON DELETE RESTRICT;


--
-- Name: release_track release_track_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_track
    ADD CONSTRAINT release_track_release_id_fkey FOREIGN KEY (release_id) REFERENCES public.local_release(id) ON DELETE RESTRICT;


--
-- Name: release_track release_track_track_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.release_track
    ADD CONSTRAINT release_track_track_id_fkey FOREIGN KEY (track_id) REFERENCES public.local_track(id) ON DELETE RESTRICT;


--
-- Name: scan_pipeline_analysis scan_pipeline_analysis_scan_operation_id_scan_attempt_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_analysis
    ADD CONSTRAINT scan_pipeline_analysis_scan_operation_id_scan_attempt_fkey FOREIGN KEY (scan_operation_id, scan_attempt) REFERENCES public.scan_pipeline_run(scan_operation_id, scan_attempt) ON DELETE CASCADE;


--
-- Name: scan_pipeline_folder scan_pipeline_folder_scan_operation_id_scan_attempt_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_folder
    ADD CONSTRAINT scan_pipeline_folder_scan_operation_id_scan_attempt_fkey FOREIGN KEY (scan_operation_id, scan_attempt) REFERENCES public.scan_pipeline_run(scan_operation_id, scan_attempt) ON DELETE CASCADE;


--
-- Name: scan_pipeline_match_request scan_pipeline_match_request_scan_operation_id_scan_attempt_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_match_request
    ADD CONSTRAINT scan_pipeline_match_request_scan_operation_id_scan_attempt_fkey FOREIGN KEY (scan_operation_id, scan_attempt) REFERENCES public.scan_pipeline_run(scan_operation_id, scan_attempt) ON DELETE CASCADE;


--
-- Name: scan_pipeline_run scan_pipeline_run_scan_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scan_pipeline_run
    ADD CONSTRAINT scan_pipeline_run_scan_operation_id_fkey FOREIGN KEY (scan_operation_id) REFERENCES public.operation(id) ON DELETE CASCADE;


--
-- Name: source_analysis_artifact source_analysis_artifact_execution_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_artifact
    ADD CONSTRAINT source_analysis_artifact_execution_fkey FOREIGN KEY (work_id, owner_operation_id, owner_operation_attempt, owner_job_id) REFERENCES public.source_analysis_work_execution(work_id, operation_id, operation_attempt, job_id) ON DELETE RESTRICT;


--
-- Name: source_analysis_artifact source_analysis_artifact_work_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_artifact
    ADD CONSTRAINT source_analysis_artifact_work_id_fkey FOREIGN KEY (work_id) REFERENCES public.source_analysis_work(id) ON DELETE RESTRICT;


--
-- Name: source_analysis_step source_analysis_step_execution_operation_id_execution_oper_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_step
    ADD CONSTRAINT source_analysis_step_execution_operation_id_execution_oper_fkey FOREIGN KEY (execution_operation_id, execution_operation_attempt, execution_job_id) REFERENCES public.operation(id, attempt, river_job_id) DEFERRABLE INITIALLY DEFERRED;


--
-- Name: source_analysis_step source_analysis_step_success_fingerprint_result_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_step
    ADD CONSTRAINT source_analysis_step_success_fingerprint_result_id_fkey FOREIGN KEY (success_fingerprint_result_id) REFERENCES public.media_fingerprint_result(id) ON DELETE RESTRICT;


--
-- Name: source_analysis_step source_analysis_step_success_metadata_result_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_step
    ADD CONSTRAINT source_analysis_step_success_metadata_result_id_fkey FOREIGN KEY (success_metadata_result_id) REFERENCES public.media_metadata_result(id) ON DELETE RESTRICT;


--
-- Name: source_analysis_step source_analysis_step_success_probe_variant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_step
    ADD CONSTRAINT source_analysis_step_success_probe_variant_id_fkey FOREIGN KEY (success_probe_variant_id) REFERENCES public.media_variant(id) ON DELETE RESTRICT;


--
-- Name: source_analysis_step source_analysis_step_success_sha_variant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_step
    ADD CONSTRAINT source_analysis_step_success_sha_variant_id_fkey FOREIGN KEY (success_sha_variant_id) REFERENCES public.media_variant(id) ON DELETE RESTRICT;


--
-- Name: source_analysis_step source_analysis_step_work_hold_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_step
    ADD CONSTRAINT source_analysis_step_work_hold_fkey FOREIGN KEY (execution_operation_id, work_id) REFERENCES public.operation_source_work_hold(operation_id, work_id) DEFERRABLE INITIALLY DEFERRED;


--
-- Name: source_analysis_step source_analysis_step_work_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_step
    ADD CONSTRAINT source_analysis_step_work_id_fkey FOREIGN KEY (work_id) REFERENCES public.source_analysis_work(id) ON DELETE CASCADE;


--
-- Name: source_analysis_work_artifact_binding source_analysis_work_artifact_binding_artifact_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_work_artifact_binding
    ADD CONSTRAINT source_analysis_work_artifact_binding_artifact_fk FOREIGN KEY (work_id, artifact_id) REFERENCES public.source_analysis_artifact(work_id, id) ON DELETE CASCADE;


--
-- Name: source_analysis_work_artifact_binding source_analysis_work_artifact_binding_execution_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_work_artifact_binding
    ADD CONSTRAINT source_analysis_work_artifact_binding_execution_fk FOREIGN KEY (work_id, borrower_operation_id, borrower_operation_attempt, borrower_job_id) REFERENCES public.source_analysis_work_execution(work_id, operation_id, operation_attempt, job_id) ON DELETE SET NULL (borrower_operation_id, borrower_operation_attempt, borrower_job_id);


--
-- Name: source_analysis_work_artifact_binding source_analysis_work_artifact_binding_work_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_work_artifact_binding
    ADD CONSTRAINT source_analysis_work_artifact_binding_work_id_fkey FOREIGN KEY (work_id) REFERENCES public.source_analysis_work(id) ON DELETE CASCADE;


--
-- Name: source_analysis_work source_analysis_work_current_location_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_work
    ADD CONSTRAINT source_analysis_work_current_location_fk FOREIGN KEY (current_location_id, source_root_id) REFERENCES public.source_location(id, source_root_id) ON DELETE SET NULL (current_location_id);


--
-- Name: source_analysis_work_execution source_analysis_work_execution_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_work_execution
    ADD CONSTRAINT source_analysis_work_execution_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: source_analysis_work_execution source_analysis_work_execution_work_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_work_execution
    ADD CONSTRAINT source_analysis_work_execution_work_id_fkey FOREIGN KEY (work_id) REFERENCES public.source_analysis_work(id) ON DELETE CASCADE;


--
-- Name: source_cleanup_completion source_cleanup_completion_media_variant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_completion
    ADD CONSTRAINT source_cleanup_completion_media_variant_id_fkey FOREIGN KEY (media_variant_id) REFERENCES public.media_variant(id) ON DELETE CASCADE;


--
-- Name: source_cleanup_completion source_cleanup_completion_source_root_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_completion
    ADD CONSTRAINT source_cleanup_completion_source_root_id_fkey FOREIGN KEY (source_root_id) REFERENCES public.source_root(id) ON DELETE CASCADE;


--
-- Name: source_cleanup_explicit_retry source_cleanup_explicit_retry_consumed_claim_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry
    ADD CONSTRAINT source_cleanup_explicit_retry_consumed_claim_fkey FOREIGN KEY (recovery_operation_id, consumed_application_attempt, consumed_river_job_id, consumed_claim_uuid) REFERENCES public.publication_execution_claim(operation_id, application_attempt, river_job_id, claim_uuid) ON DELETE RESTRICT;


--
-- Name: source_cleanup_explicit_retry_item source_cleanup_explicit_retry_item_id_original_operation_i_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry_item
    ADD CONSTRAINT source_cleanup_explicit_retry_item_id_original_operation_i_fkey FOREIGN KEY (item_id, original_operation_id) REFERENCES public.source_cleanup_item(id, operation_id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_explicit_retry_item source_cleanup_explicit_retry_item_item_id_owner_uuid_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry_item
    ADD CONSTRAINT source_cleanup_explicit_retry_item_item_id_owner_uuid_fkey FOREIGN KEY (item_id, owner_uuid) REFERENCES public.source_cleanup_owner(item_id, owner_uuid) ON DELETE RESTRICT;


--
-- Name: source_cleanup_explicit_retry_item source_cleanup_explicit_retry_item_retry_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry_item
    ADD CONSTRAINT source_cleanup_explicit_retry_item_retry_id_fkey FOREIGN KEY (retry_id) REFERENCES public.source_cleanup_explicit_retry(id) ON DELETE CASCADE;


--
-- Name: source_cleanup_explicit_retry source_cleanup_explicit_retry_original_claim_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry
    ADD CONSTRAINT source_cleanup_explicit_retry_original_claim_fkey FOREIGN KEY (original_operation_id, original_claim_uuid) REFERENCES public.publication_execution_claim(operation_id, claim_uuid) ON DELETE RESTRICT;


--
-- Name: source_cleanup_explicit_retry source_cleanup_explicit_retry_original_operation_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry
    ADD CONSTRAINT source_cleanup_explicit_retry_original_operation_fkey FOREIGN KEY (original_operation_id, original_application_attempt, original_river_job_id) REFERENCES public.operation(id, attempt, river_job_id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_explicit_retry source_cleanup_explicit_retry_position_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry
    ADD CONSTRAINT source_cleanup_explicit_retry_position_id_fkey FOREIGN KEY (position_id) REFERENCES public.release_track(id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_explicit_retry source_cleanup_explicit_retry_recovery_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry
    ADD CONSTRAINT source_cleanup_explicit_retry_recovery_operation_id_fkey FOREIGN KEY (recovery_operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_explicit_retry_resolution source_cleanup_explicit_retry_resolu_recovery_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry_resolution
    ADD CONSTRAINT source_cleanup_explicit_retry_resolu_recovery_operation_id_fkey FOREIGN KEY (recovery_operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_explicit_retry_resolution source_cleanup_explicit_retry_resolution_item_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry_resolution
    ADD CONSTRAINT source_cleanup_explicit_retry_resolution_item_id_fkey FOREIGN KEY (item_id) REFERENCES public.source_cleanup_item(id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_explicit_retry_resolution source_cleanup_explicit_retry_resolution_retry_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry_resolution
    ADD CONSTRAINT source_cleanup_explicit_retry_resolution_retry_id_fkey FOREIGN KEY (retry_id) REFERENCES public.source_cleanup_explicit_retry(id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_item source_cleanup_item_mutation_claim_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_item
    ADD CONSTRAINT source_cleanup_item_mutation_claim_fkey FOREIGN KEY (operation_id, mutation_claim_uuid) REFERENCES public.publication_execution_claim(operation_id, claim_uuid) ON DELETE RESTRICT;


--
-- Name: source_cleanup_item source_cleanup_item_operation_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_item
    ADD CONSTRAINT source_cleanup_item_operation_fkey FOREIGN KEY (operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_item source_cleanup_item_position_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_item
    ADD CONSTRAINT source_cleanup_item_position_fkey FOREIGN KEY (position_id) REFERENCES public.release_track(id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_owner source_cleanup_owner_item_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_owner
    ADD CONSTRAINT source_cleanup_owner_item_fkey FOREIGN KEY (item_id, operation_id) REFERENCES public.source_cleanup_item(id, operation_id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_owner source_cleanup_owner_operation_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_owner
    ADD CONSTRAINT source_cleanup_owner_operation_fkey FOREIGN KEY (operation_id, application_attempt, river_job_id) REFERENCES public.operation(id, attempt, river_job_id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_recovery_item source_cleanup_recovery_item_item_id_original_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_recovery_item
    ADD CONSTRAINT source_cleanup_recovery_item_item_id_original_operation_id_fkey FOREIGN KEY (item_id, original_operation_id) REFERENCES public.source_cleanup_item(id, operation_id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_recovery_item source_cleanup_recovery_item_original_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_recovery_item
    ADD CONSTRAINT source_cleanup_recovery_item_original_operation_id_fkey FOREIGN KEY (original_operation_id) REFERENCES public.source_cleanup_recovery_state(original_operation_id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_recovery_state source_cleanup_recovery_state_original_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_recovery_state
    ADD CONSTRAINT source_cleanup_recovery_state_original_operation_id_fkey FOREIGN KEY (original_operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: source_cleanup_explicit_retry source_cleanup_retry_frontier_revision_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_explicit_retry
    ADD CONSTRAINT source_cleanup_retry_frontier_revision_fkey FOREIGN KEY (original_operation_id, frontier_revision) REFERENCES public.source_cleanup_recovery_state(original_operation_id, revision) ON DELETE RESTRICT;


--
-- Name: source_location source_location_media_variant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_location
    ADD CONSTRAINT source_location_media_variant_id_fkey FOREIGN KEY (media_variant_id) REFERENCES public.media_variant(id) ON DELETE RESTRICT;


--
-- Name: source_location source_location_source_root_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_location
    ADD CONSTRAINT source_location_source_root_id_fkey FOREIGN KEY (source_root_id) REFERENCES public.source_root(id) ON DELETE CASCADE;


--
-- Name: source_scan_candidate source_scan_candidate_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_scan_candidate
    ADD CONSTRAINT source_scan_candidate_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.operation(id) ON DELETE CASCADE;


--
-- Name: source_work_variant_identity source_work_variant_identity_media_variant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_work_variant_identity
    ADD CONSTRAINT source_work_variant_identity_media_variant_id_fkey FOREIGN KEY (media_variant_id) REFERENCES public.media_variant(id) ON DELETE RESTRICT;


--
-- Name: source_work_variant_identity source_work_variant_identity_work_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_work_variant_identity
    ADD CONSTRAINT source_work_variant_identity_work_id_fkey FOREIGN KEY (work_id) REFERENCES public.source_analysis_work(id) ON DELETE CASCADE;


--
-- Name: tools_execution_claim tools_execution_claim_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tools_execution_claim
    ADD CONSTRAINT tools_execution_claim_operation_id_fkey FOREIGN KEY (operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: track_artist track_artist_artist_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_artist
    ADD CONSTRAINT track_artist_artist_id_fkey FOREIGN KEY (artist_id) REFERENCES public.local_artist(id) ON DELETE RESTRICT;


--
-- Name: track_artist track_artist_track_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_artist
    ADD CONSTRAINT track_artist_track_id_fkey FOREIGN KEY (track_id) REFERENCES public.local_track(id) ON DELETE CASCADE;


--
-- Name: track_edition_revision track_edition_revision_track_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_edition_revision
    ADD CONSTRAINT track_edition_revision_track_id_fkey FOREIGN KEY (track_id) REFERENCES public.local_track(id) ON DELETE CASCADE;


--
-- Name: track_publication_attempt track_publication_attempt_operation_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_publication_attempt
    ADD CONSTRAINT track_publication_attempt_operation_fkey FOREIGN KEY (operation_id) REFERENCES public.operation(id) ON DELETE RESTRICT;


--
-- Name: track_publication_attempt track_publication_attempt_position_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_publication_attempt
    ADD CONSTRAINT track_publication_attempt_position_fkey FOREIGN KEY (position_id) REFERENCES public.release_track(id) ON DELETE RESTRICT;


--
-- Name: track_publication track_publication_position_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_publication
    ADD CONSTRAINT track_publication_position_fkey FOREIGN KEY (position_id) REFERENCES public.release_track(id) ON DELETE RESTRICT;


--
-- Name: track_source track_source_media_variant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_source
    ADD CONSTRAINT track_source_media_variant_id_fkey FOREIGN KEY (media_variant_id) REFERENCES public.media_variant(id) ON DELETE RESTRICT;


--
-- Name: track_source track_source_source_metadata_result_fk; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_source
    ADD CONSTRAINT track_source_source_metadata_result_fk FOREIGN KEY (source_metadata_result_id) REFERENCES public.media_metadata_result(id) ON DELETE RESTRICT;


--
-- Name: track_source track_source_track_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_source
    ADD CONSTRAINT track_source_track_id_fkey FOREIGN KEY (track_id) REFERENCES public.local_track(id) ON DELETE CASCADE;

INSERT INTO public.genre_catalog (singleton) VALUES (true);
INSERT INTO public.incoming_grouping_state (singleton, revision, needs_refresh) VALUES (true, 0, true);
INSERT INTO public.publication_namespace_state (singleton, output_epoch) VALUES (true, gen_random_uuid());
INSERT INTO public.provider (id, code) VALUES ('00000000-0000-4000-8000-000000000001', 'local');
