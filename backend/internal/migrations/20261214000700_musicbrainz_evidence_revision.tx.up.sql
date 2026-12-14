-- Unwritten keys have revision zero. Keep the guard after evidence or its
-- source is deleted so that a previously observed key cannot return to zero.
CREATE TABLE public.musicbrainz_evidence_revision (
    provider_source_id uuid NOT NULL,
    entity_kind text NOT NULL CHECK (entity_kind IN ('artist', 'release', 'recording')),
    provider_key text NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    last_writer xid8 NOT NULL,
    base_revision bigint NOT NULL CHECK (base_revision >= 0),
    PRIMARY KEY (provider_source_id, entity_kind, provider_key)
);

CREATE FUNCTION public.advance_musicbrainz_evidence_revision(
    provider_source_id uuid, entity_kind text, provider_key text, observed bigint
) RETURNS void
LANGUAGE plpgsql VOLATILE
AS $$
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
$$;

-- Resolve provider identity independently of the guard snapshot: a writable
-- CTE can create the provider in the same statement as its first evidence.
-- Use the provider itself, not the source row (which may be cascading deletes).
CREATE FUNCTION public.is_musicbrainz_evidence_provider(evidence_provider_id uuid) RETURNS boolean
LANGUAGE sql VOLATILE
AS $$
    SELECT EXISTS (SELECT 1 FROM public.provider WHERE id = $1 AND code = 'musicbrainz');
$$;

-- Observe revisions from the original DML snapshot even if the statement
-- waited on its target row or an FK check.
CREATE FUNCTION public.advance_musicbrainz_evidence_revisions() RETURNS trigger
LANGUAGE plpgsql STABLE
AS $$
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
$$;

CREATE TRIGGER advance_musicbrainz_evidence_revisions
AFTER INSERT OR UPDATE OR DELETE ON public.provider_source_entity
FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_evidence_revisions();

CREATE TRIGGER advance_musicbrainz_evidence_revisions
AFTER INSERT OR UPDATE OF provider_source_id, provider_id, cache_key, payload, fetched_at, revision,
    accepted_generation, accepted_payload_sha256, accepted_configuration_identity OR DELETE ON public.provider_response_cache
FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_evidence_revisions();

CREATE TRIGGER advance_musicbrainz_evidence_revisions
AFTER INSERT OR UPDATE OR DELETE ON public.musicbrainz_lookup_issue
FOR EACH ROW EXECUTE FUNCTION public.advance_musicbrainz_evidence_revisions();
