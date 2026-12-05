CREATE TABLE public.provider_musicbrainz_ttl_cooldown (
    provider_source_id uuid NOT NULL REFERENCES public.provider_source(id) ON DELETE CASCADE,
    configuration_identity text NOT NULL,
    operation_kind text NOT NULL,
    provider_cache_key text NOT NULL,
    cooldown_until timestamptz NOT NULL,
    PRIMARY KEY (provider_source_id, configuration_identity, operation_kind, provider_cache_key)
);
