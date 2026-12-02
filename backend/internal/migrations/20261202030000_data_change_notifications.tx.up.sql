-- Scoped local read-model wake-ups. A notification names an affected object or
-- list scope; it never carries the changed data itself. PostgreSQL collapses
-- identical channel/payload pairs notified from one transaction, so repeated
-- row changes in one commit produce one wake-up per scope and identity.

CREATE FUNCTION public.notify_data_change(p_scope text, p_id uuid DEFAULT NULL) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    IF p_id IS NULL THEN
        PERFORM pg_notify('melotrove_data_changed', jsonb_build_object('scope', p_scope)::text);
    ELSE
        PERFORM pg_notify('melotrove_data_changed', jsonb_build_object('scope', p_scope, 'id', p_id)::text);
    END IF;
END;
$$;

-- Emit a release and every local artist credited on it. The artist scope keeps
-- an open artist screen current when a release title, position or cover changes.
CREATE FUNCTION public.notify_library_release(p_release_id uuid) RETURNS void
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_library_track(p_track_id uuid) RETURNS void
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_library_recording(p_recording_id uuid) RETURNS void
LANGUAGE plpgsql AS $$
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

-- A media variant can feed several positions. Availability and selected-source
-- changes are visible on each owning release. Return whether any library
-- position is linked so unlinked source scans do not wake the library.
CREATE FUNCTION public.notify_library_media_variant(p_media_variant_id uuid) RETURNS boolean
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_library_source_root(p_root_id uuid) RETURNS boolean
LANGUAGE plpgsql AS $$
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

-- Accepted provider data is visible through local bindings. A projection or
-- discography refresh must invalidate the affected artist/release even when no
-- owner row was written.
CREATE FUNCTION public.notify_library_artist_mbid(p_artist_mbid uuid) RETURNS void
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_library_provider_release(p_provider_id uuid, p_provider_release_id uuid) RETURNS void
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_library_provider_recording(p_provider_id uuid, p_provider_recording_id uuid) RETURNS void
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_library_provider_artist(p_provider_id uuid, p_provider_artist_id uuid) RETURNS void
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_library_provider_source_entity(
    p_provider_id uuid, p_entity_kind text, p_provider_key text
) RETURNS void
LANGUAGE plpgsql AS $$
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

-- Missing release groups are attributed to local artists through accepted
-- artist credits, not through a provider_local_release binding.
CREATE FUNCTION public.notify_library_provider_release_credits(p_fields jsonb) RETURNS void
LANGUAGE plpgsql AS $$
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
$$;

CREATE FUNCTION public.notify_incoming_group(p_group_id uuid) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    IF p_group_id IS NULL THEN
        RETURN;
    END IF;
    PERFORM public.notify_data_change('incoming-group', p_group_id);
    PERFORM public.notify_data_change('incoming-list');
    PERFORM public.notify_data_change('incoming-count');
END;
$$;

-- Evaluation and authority rows only change one group's detail; they do not
-- alter membership or the visible count.
CREATE FUNCTION public.notify_incoming_group_detail(p_group_id uuid) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    IF p_group_id IS NULL THEN
        RETURN;
    END IF;
    PERFORM public.notify_data_change('incoming-group', p_group_id);
END;
$$;

-- A live track_source association hides dormant incoming membership. Only the
-- first link and the last unlink change the visible list/count.
CREATE FUNCTION public.notify_incoming_media_variant(p_media_variant_id uuid) RETURNS void
LANGUAGE plpgsql AS $$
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

-- Manual/automatic track-source authority changes only one matching review.
CREATE FUNCTION public.notify_incoming_media_variant_detail(p_media_variant_id uuid) RETURNS void
LANGUAGE plpgsql AS $$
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

-- Resolve groups by the work identity directly. A removed or remapped identity
-- can no longer be looked up through the updated table.
CREATE FUNCTION public.notify_incoming_work(p_work_id uuid) RETURNS void
LANGUAGE plpgsql AS $$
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

-- A shared metadata result can be corrected after several groups already use
-- it. Tags and their encoding are group detail, not membership or count.
CREATE FUNCTION public.notify_incoming_metadata_result(p_result_id uuid) RETURNS void
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_local_artist_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_local_release_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_local_track_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_local_recording_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_release_track_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_release_medium_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_release_artist_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_track_artist_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_recording_artist_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_track_publication_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_track_source_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_release_publication_cover_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_library_artist_photo_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_provider_local_artist_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_provider_local_release_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_provider_local_recording_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_provider_artist_discography_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.provider_source_id IS NOT DISTINCT FROM NEW.provider_source_id
           AND OLD.provider_id IS NOT DISTINCT FROM NEW.provider_id
           AND OLD.configuration_identity IS NOT DISTINCT FROM NEW.configuration_identity
           AND OLD.artist_mbid IS NOT DISTINCT FROM NEW.artist_mbid
           AND OLD.release_count IS NOT DISTINCT FROM NEW.release_count THEN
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

CREATE FUNCTION public.notify_provider_source_entity_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_provider_source_release_track_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_provider_source_release_artist_credit_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_source_location_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_source_root_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_publication_namespace_state_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_app_setting_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_incoming_group_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_incoming_group_member_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_incoming_group_matching_authority_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_incoming_match_evaluation_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_incoming_match_evaluation_member_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_incoming_group_detail(OLD.group_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_incoming_group_detail(NEW.group_id);
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.notify_incoming_match_evaluation_location_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_incoming_group_detail(OLD.group_id);
        RETURN OLD;
    END IF;
    PERFORM public.notify_incoming_group_detail(NEW.group_id);
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.notify_source_work_variant_identity_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_media_metadata_result_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE FUNCTION public.notify_incoming_grouping_state_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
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

CREATE TRIGGER local_artist_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.local_artist
FOR EACH ROW EXECUTE FUNCTION public.notify_local_artist_data_change();

CREATE TRIGGER local_release_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.local_release
FOR EACH ROW EXECUTE FUNCTION public.notify_local_release_data_change();

CREATE TRIGGER local_track_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.local_track
FOR EACH ROW EXECUTE FUNCTION public.notify_local_track_data_change();

CREATE TRIGGER local_recording_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.local_recording
FOR EACH ROW EXECUTE FUNCTION public.notify_local_recording_data_change();

CREATE TRIGGER release_track_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.release_track
FOR EACH ROW EXECUTE FUNCTION public.notify_release_track_data_change();

CREATE TRIGGER release_medium_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.release_medium
FOR EACH ROW EXECUTE FUNCTION public.notify_release_medium_data_change();

CREATE TRIGGER release_artist_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.release_artist
FOR EACH ROW EXECUTE FUNCTION public.notify_release_artist_data_change();

CREATE TRIGGER track_artist_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.track_artist
FOR EACH ROW EXECUTE FUNCTION public.notify_track_artist_data_change();

CREATE TRIGGER recording_artist_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.recording_artist
FOR EACH ROW EXECUTE FUNCTION public.notify_recording_artist_data_change();

CREATE TRIGGER track_publication_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.track_publication
FOR EACH ROW EXECUTE FUNCTION public.notify_track_publication_data_change();

CREATE TRIGGER track_source_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.track_source
FOR EACH ROW EXECUTE FUNCTION public.notify_track_source_data_change();

CREATE TRIGGER release_publication_cover_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.release_publication_cover
FOR EACH ROW EXECUTE FUNCTION public.notify_release_publication_cover_data_change();

CREATE TRIGGER library_artist_photo_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.library_artist_photo
FOR EACH ROW EXECUTE FUNCTION public.notify_library_artist_photo_data_change();

CREATE TRIGGER provider_local_artist_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.provider_local_artist
FOR EACH ROW EXECUTE FUNCTION public.notify_provider_local_artist_data_change();

CREATE TRIGGER provider_local_release_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.provider_local_release
FOR EACH ROW EXECUTE FUNCTION public.notify_provider_local_release_data_change();

CREATE TRIGGER provider_local_recording_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.provider_local_recording
FOR EACH ROW EXECUTE FUNCTION public.notify_provider_local_recording_data_change();

CREATE TRIGGER provider_artist_discography_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.provider_artist_discography
FOR EACH ROW EXECUTE FUNCTION public.notify_provider_artist_discography_data_change();

CREATE TRIGGER provider_source_entity_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.provider_source_entity
FOR EACH ROW EXECUTE FUNCTION public.notify_provider_source_entity_data_change();

CREATE TRIGGER provider_source_release_track_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.provider_source_release_track
FOR EACH ROW EXECUTE FUNCTION public.notify_provider_source_release_track_data_change();

CREATE TRIGGER provider_source_release_artist_credit_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.provider_source_release_artist_credit
FOR EACH ROW EXECUTE FUNCTION public.notify_provider_source_release_artist_credit_data_change();

CREATE TRIGGER source_location_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.source_location
FOR EACH ROW EXECUTE FUNCTION public.notify_source_location_data_change();

CREATE TRIGGER source_root_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.source_root
FOR EACH ROW EXECUTE FUNCTION public.notify_source_root_data_change();

CREATE TRIGGER publication_namespace_state_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.publication_namespace_state
FOR EACH ROW EXECUTE FUNCTION public.notify_publication_namespace_state_data_change();

CREATE TRIGGER app_setting_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.app_setting
FOR EACH ROW EXECUTE FUNCTION public.notify_app_setting_data_change();

CREATE TRIGGER incoming_group_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.incoming_group
FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_group_data_change();

CREATE TRIGGER incoming_group_member_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.incoming_group_member
FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_group_member_data_change();

CREATE TRIGGER incoming_group_matching_authority_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.incoming_group_matching_authority
FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_group_matching_authority_data_change();

CREATE TRIGGER incoming_match_evaluation_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.incoming_match_evaluation
FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_match_evaluation_data_change();

CREATE TRIGGER incoming_match_evaluation_member_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.incoming_match_evaluation_member
FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_match_evaluation_member_data_change();

CREATE TRIGGER incoming_match_evaluation_location_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.incoming_match_evaluation_location
FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_match_evaluation_location_data_change();

CREATE TRIGGER source_work_variant_identity_data_change
AFTER INSERT OR UPDATE OR DELETE ON public.source_work_variant_identity
FOR EACH ROW EXECUTE FUNCTION public.notify_source_work_variant_identity_data_change();

CREATE TRIGGER media_metadata_result_data_change
AFTER UPDATE ON public.media_metadata_result
FOR EACH ROW EXECUTE FUNCTION public.notify_media_metadata_result_data_change();

CREATE TRIGGER incoming_grouping_state_data_change
AFTER UPDATE ON public.incoming_grouping_state
FOR EACH ROW EXECUTE FUNCTION public.notify_incoming_grouping_state_data_change();

-- Reverse lookups used by the notification functions. The existing primary
-- keys do not cover these access paths.
CREATE INDEX IF NOT EXISTS release_track_track_id_idx ON public.release_track (track_id);
CREATE INDEX IF NOT EXISTS track_source_media_variant_idx ON public.track_source (media_variant_id);
CREATE INDEX IF NOT EXISTS incoming_group_member_location_work_idx ON public.incoming_group_member_location (work_id);
CREATE INDEX IF NOT EXISTS source_analysis_step_success_metadata_result_idx
    ON public.source_analysis_step (success_metadata_result_id)
    WHERE success_metadata_result_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS provider_artist_lower_provider_key_idx
    ON public.provider_artist (lower(provider_key));
