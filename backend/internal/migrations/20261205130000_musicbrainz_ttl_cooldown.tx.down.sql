DO $$
DECLARE live_delivery boolean;
BEGIN
    IF EXISTS (SELECT 1 FROM public.provider_musicbrainz_ttl_cooldown WHERE cooldown_until > now())
       OR EXISTS (SELECT 1 FROM public.operation
                  WHERE state IN ('queued', 'running')
                    AND (input_snapshot ? 'ttl_refresh'
                         OR input_snapshot ? 'initial_acquisition')
                    AND kind IN ('provider_artist_lookup', 'provider_release_lookup',
                                 'provider_recording_lookup', 'provider_artist_release_browse')) THEN
        RAISE EXCEPTION 'cannot discard active MusicBrainz TTL cooldown authority';
    END IF;
    IF EXISTS (SELECT 1 FROM information_schema.columns
               WHERE table_schema='public' AND table_name='river_job' AND column_name='args') THEN
        EXECUTE $query$SELECT EXISTS (
        SELECT 1 FROM public.river_job job JOIN public.operation op
            ON job.args->>'operation_id'=op.id::text
        WHERE job.kind='provider_fetch_v1' AND job.state::text IN ('available','pending','running','retryable','scheduled')
          AND (op.input_snapshot ? 'ttl_refresh'
               OR op.input_snapshot ? 'initial_acquisition')
        )$query$ INTO live_delivery;
        IF live_delivery THEN
            RAISE EXCEPTION 'cannot discard active MusicBrainz TTL delivery';
        END IF;
    END IF;
END;
$$;
DROP TABLE public.provider_musicbrainz_ttl_cooldown;
