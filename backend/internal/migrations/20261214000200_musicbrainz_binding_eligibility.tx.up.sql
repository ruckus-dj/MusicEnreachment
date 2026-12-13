-- An identity can exist before its registry object. Aliases refer to a retired
-- identity at the old end and a bindable identity at the flattened target.
CREATE TABLE public.musicbrainz_binding_eligibility (
    provider_id uuid NOT NULL REFERENCES public.provider(id) ON DELETE CASCADE,
    entity_kind text NOT NULL CHECK (entity_kind IN ('artist', 'release', 'recording')),
    provider_key text NOT NULL,
    bindable boolean NOT NULL DEFAULT true,
    retired_mbid uuid GENERATED ALWAYS AS (CASE WHEN NOT bindable THEN provider_key::uuid END) STORED,
    PRIMARY KEY (provider_id, entity_kind, provider_key),
    UNIQUE (provider_id, entity_kind, provider_key, bindable),
    CHECK (bindable OR provider_key = retired_mbid::text)
);

CREATE FUNCTION public.provision_musicbrainz_binding_identity(identity_provider uuid, identity_kind text, identity_key text)
RETURNS void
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

CREATE FUNCTION public.provision_musicbrainz_registry_identity() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    PERFORM public.provision_musicbrainz_binding_identity(NEW.provider_id, TG_ARGV[0], NEW.binding_provider_key);
    RETURN NULL;
END;
$$;

-- Binding writers need not supply any witness columns. The composite registry
-- FKs also enforce these values across concurrent registry edits; cascades
-- preserve rekeys/reparenting only when the new identity can be bound.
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

ALTER TABLE public.musicbrainz_accepted_alias
    ADD COLUMN old_provider_key text GENERATED ALWAYS AS (old_mbid::text) STORED NOT NULL,
    ADD COLUMN target_provider_key text GENERATED ALWAYS AS (target_mbid::text) STORED NOT NULL,
    ADD COLUMN old_bindable boolean GENERATED ALWAYS AS (false) STORED NOT NULL,
    ADD COLUMN target_bindable boolean GENERATED ALWAYS AS (true) STORED NOT NULL;

-- Backfill alias sources before targets and registry rows. A pre-existing
-- chain/cycle or binding against a retired key will fail FK validation below.
INSERT INTO public.musicbrainz_binding_eligibility (provider_id, entity_kind, provider_key, bindable)
SELECT provider_id, entity_kind, old_provider_key, false FROM public.musicbrainz_accepted_alias;

INSERT INTO public.musicbrainz_binding_eligibility (provider_id, entity_kind, provider_key)
SELECT DISTINCT provider_id, entity_kind, target_provider_key FROM public.musicbrainz_accepted_alias
ON CONFLICT (provider_id, entity_kind, provider_key) DO NOTHING;

ALTER TABLE public.musicbrainz_accepted_alias
    ADD CONSTRAINT musicbrainz_alias_old_retired_fk
        FOREIGN KEY (provider_id, entity_kind, old_provider_key, old_bindable)
        REFERENCES public.musicbrainz_binding_eligibility (provider_id, entity_kind, provider_key, bindable),
    ADD CONSTRAINT musicbrainz_alias_target_eligible_fk
        FOREIGN KEY (provider_id, entity_kind, target_provider_key, target_bindable)
        REFERENCES public.musicbrainz_binding_eligibility (provider_id, entity_kind, provider_key, bindable);
CREATE INDEX musicbrainz_alias_old_identity_idx
    ON public.musicbrainz_accepted_alias (provider_id, entity_kind, old_provider_key);
CREATE INDEX musicbrainz_alias_target_identity_idx
    ON public.musicbrainz_accepted_alias (provider_id, entity_kind, target_provider_key);

ALTER TABLE public.musicbrainz_binding_eligibility
    ADD CONSTRAINT musicbrainz_retired_identity_alias_fk FOREIGN KEY (provider_id, entity_kind, retired_mbid)
        REFERENCES public.musicbrainz_accepted_alias (provider_id, entity_kind, old_mbid);
CREATE INDEX musicbrainz_retired_identity_alias_idx
    ON public.musicbrainz_binding_eligibility (provider_id, entity_kind, retired_mbid)
    WHERE retired_mbid IS NOT NULL;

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

-- AFTER triggers see stored generated columns and run only for rows actually
-- affected. Run maintenance before the internal AFTER FK triggers.
CREATE TRIGGER "00_musicbrainz_alias_eligibility"
    AFTER INSERT OR UPDATE OR DELETE ON public.musicbrainz_accepted_alias
    FOR EACH ROW EXECUTE FUNCTION public.maintain_musicbrainz_alias_eligibility();

DO $$
DECLARE
    kind text;
    registry text;
    binding text;
    registry_id text;
BEGIN
    FOREACH kind IN ARRAY ARRAY['artist', 'release', 'recording'] LOOP
        registry := 'provider_' || kind;
        binding := 'provider_local_' || kind;
        registry_id := registry || '_id';

        EXECUTE format('ALTER TABLE public.%I
            ADD COLUMN binding_provider_key text GENERATED ALWAYS AS (lower(provider_key)) STORED NOT NULL,
            ADD UNIQUE (provider_id, id, binding_provider_key)', registry);
        EXECUTE format('INSERT INTO public.musicbrainz_binding_eligibility (provider_id, entity_kind, provider_key)
            SELECT DISTINCT provider_id, %L, binding_provider_key FROM public.%I
            ON CONFLICT (provider_id, entity_kind, provider_key) DO NOTHING', kind, registry);
        -- Provision at registration so independent tracks on a release with no
        -- bindings yet still share only a read-side FK check.
        EXECUTE format('CREATE TRIGGER "00_musicbrainz_registry_identity"
            AFTER INSERT OR UPDATE OF provider_id, provider_key ON public.%I
            FOR EACH ROW EXECUTE FUNCTION public.provision_musicbrainz_registry_identity(%L)', registry, kind);

        EXECUTE format('ALTER TABLE public.%I
            ADD COLUMN binding_provider_key text,
            ADD COLUMN binding_entity_kind text GENERATED ALWAYS AS (%L::text) STORED NOT NULL,
            ADD COLUMN binding_requires_live boolean GENERATED ALWAYS AS (true) STORED NOT NULL', binding, kind);
        EXECUTE format('UPDATE public.%I b SET binding_provider_key = r.binding_provider_key
            FROM public.%I r WHERE (r.provider_id, r.id) = (b.provider_id, b.%I)', binding, registry, registry_id);
        EXECUTE format('ALTER TABLE public.%I
            ALTER COLUMN binding_provider_key SET NOT NULL,
            ADD FOREIGN KEY (provider_id, %I, binding_provider_key)
                REFERENCES public.%I (provider_id, id, binding_provider_key) ON UPDATE CASCADE,
            ADD CONSTRAINT %I FOREIGN KEY (provider_id, binding_entity_kind, binding_provider_key, binding_requires_live)
                REFERENCES public.musicbrainz_binding_eligibility (provider_id, entity_kind, provider_key, bindable)',
            binding, registry_id, registry, 'musicbrainz_' || kind || '_binding_eligible_fk');
        EXECUTE format('CREATE INDEX ON public.%I (provider_id, binding_provider_key)', binding);
        EXECUTE format('CREATE TRIGGER musicbrainz_binding_identity
            BEFORE INSERT OR UPDATE OF provider_id, %I, binding_provider_key ON public.%I
            FOR EACH ROW EXECUTE FUNCTION public.derive_musicbrainz_binding_identity()', registry_id, binding);
    END LOOP;
END;
$$;

ALTER TABLE public.provider_release_track ADD CONSTRAINT musicbrainz_track_registry_release_key
    UNIQUE (provider_id, id, release_id);

ALTER TABLE public.provider_local_track
    ADD COLUMN binding_release_id uuid,
    ADD COLUMN binding_provider_key text,
    ADD COLUMN binding_entity_kind text GENERATED ALWAYS AS ('release'::text) STORED NOT NULL,
    ADD COLUMN binding_requires_live boolean GENERATED ALWAYS AS (true) STORED NOT NULL;

UPDATE public.provider_local_track b
SET binding_release_id = t.release_id, binding_provider_key = r.binding_provider_key
FROM public.provider_release_track t
JOIN public.provider_release r ON (r.provider_id, r.id) = (t.provider_id, t.release_id)
WHERE (t.provider_id, t.id) = (b.provider_id, b.provider_track_id);

ALTER TABLE public.provider_local_track
    ALTER COLUMN binding_release_id SET NOT NULL,
    ALTER COLUMN binding_provider_key SET NOT NULL,
    ADD FOREIGN KEY (provider_id, provider_track_id, binding_release_id)
        REFERENCES public.provider_release_track (provider_id, id, release_id) ON UPDATE CASCADE,
    ADD FOREIGN KEY (provider_id, binding_release_id, binding_provider_key)
        REFERENCES public.provider_release (provider_id, id, binding_provider_key) ON UPDATE CASCADE,
    ADD CONSTRAINT musicbrainz_track_binding_eligible_fk
        FOREIGN KEY (provider_id, binding_entity_kind, binding_provider_key, binding_requires_live)
        REFERENCES public.musicbrainz_binding_eligibility (provider_id, entity_kind, provider_key, bindable);

CREATE INDEX ON public.provider_local_track (provider_id, binding_release_id, binding_provider_key);
CREATE INDEX ON public.provider_local_track (provider_id, binding_provider_key);
CREATE TRIGGER musicbrainz_binding_identity
    BEFORE INSERT OR UPDATE OF provider_id, provider_track_id, binding_release_id, binding_provider_key ON public.provider_local_track
    FOR EACH ROW EXECUTE FUNCTION public.derive_musicbrainz_binding_identity();
