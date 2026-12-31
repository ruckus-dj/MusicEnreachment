-- Baseline for fresh installations. River owns its schema independently.

CREATE TABLE public.media_provider_cache (
    category text NOT NULL,
    provider_code text NOT NULL,
    digest text NOT NULL,
    request bytea NOT NULL,
    response bytea NOT NULL,
    checked_at timestamptz NOT NULL,
    retry_after timestamptz,
    PRIMARY KEY (category, provider_code, digest)
);

CREATE INDEX media_provider_cache_due ON public.media_provider_cache
    (category, provider_code, checked_at, digest);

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
    base_revision bigint DEFAULT 0 NOT NULL,
    delivery_bumps bigint DEFAULT 0 NOT NULL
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
    front_absence_providers jsonb CHECK (front_absence_providers IS NULL OR (front_status = 'absent' AND jsonb_typeof(front_absence_providers) = 'array' AND jsonb_array_length(front_absence_providers) > 0)),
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
    variant_id bytea CHECK (octet_length(variant_id) IN (16, 32)) NOT NULL,
    ready boolean DEFAULT true NOT NULL
);


--
-- Name: incoming_group_member_location; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.incoming_group_member_location (
    group_id uuid NOT NULL,
    variant_id bytea CHECK (octet_length(variant_id) IN (16, 32)) NOT NULL,
    source_root_id uuid NOT NULL,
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
    result_kind text NOT NULL,
    calc_order bigint,
    current_artist_input jsonb,
    current_fallback_input jsonb,
    CONSTRAINT incoming_match_evaluation_canonical_dependencies_check CHECK (((canonical_dependencies IS NULL) OR (jsonb_typeof(canonical_dependencies) = 'object'::text))),
    CONSTRAINT incoming_match_evaluation_evaluation_evidence_check CHECK ((jsonb_typeof(evaluation_evidence) = 'object'::text)),
    CONSTRAINT incoming_match_evaluation_grouping_epoch_check CHECK ((grouping_epoch >= 0)),
    CONSTRAINT incoming_match_evaluation_matching_authority_mode_check CHECK ((matching_authority_mode = ANY (ARRAY['automatic'::text, 'manual_review'::text]))),
    CONSTRAINT incoming_match_evaluation_matching_authority_revision_check CHECK ((matching_authority_revision >= 0)),
    CONSTRAINT incoming_match_evaluation_provider_fences_check CHECK ((jsonb_typeof(provider_fences) = 'object'::text)),
    CONSTRAINT incoming_match_evaluation_provider_snapshot_revision_check CHECK ((length(btrim(provider_snapshot_revision)) > 0)),
    CONSTRAINT incoming_match_evaluation_result_kind_check CHECK (((((result_kind = 'provider_fenced'::text) AND (fence_version = ANY (ARRAY[1, 2])) AND (provider_fences IS NOT NULL) AND (calc_order IS NULL) AND (current_artist_input IS NULL) AND (current_fallback_input IS NULL)) OR ((result_kind = 'artist_current_v1'::text) AND (fence_version = 3) AND (calc_order > 0) AND (length(btrim(evaluation_revision)) > 0) AND (current_fallback_input IS NULL) AND (jsonb_typeof(current_artist_input) = 'object'::text) AND (jsonb_typeof((current_artist_input -> 'release_ids'::text)) = 'array'::text) AND (jsonb_typeof((current_artist_input -> 'recovery'::text)) = 'boolean'::text) AND (jsonb_typeof((current_artist_input -> 'active_group_revision'::text)) = 'string'::text) AND (length(btrim((current_artist_input ->> 'active_group_revision'::text))) > 0) AND ((current_artist_input ->> 'target_sha256'::text) ~ '^[0-9a-f]{64}$'::text) AND ((current_artist_input ->> 'effective_graph_sha256'::text) ~ '^[0-9a-f]{64}$'::text) AND (provider_fences IS NULL) AND (cache_key IS NULL) AND (cache_revision IS NULL) AND (provider_snapshot_revision IS NULL) AND (canonical_dependencies IS NULL) AND (NOT canonical_review_stale)) OR ((result_kind = 'fallback_current_v1'::text) AND (fence_version = 3) AND (calc_order > 0) AND (length(btrim(evaluation_revision)) > 0) AND (current_artist_input IS NULL) AND (jsonb_typeof(current_fallback_input) = 'object'::text) AND (jsonb_typeof((current_fallback_input -> 'active_group_revision'::text)) = 'string'::text) AND (length(btrim((current_fallback_input ->> 'active_group_revision'::text))) > 0) AND ((current_fallback_input ->> 'target_sha256'::text) ~ '^[0-9a-f]{64}$'::text) AND ((current_fallback_input ->> 'plan_sha256'::text) ~ '^[0-9a-f]{64}$'::text) AND (jsonb_typeof((current_fallback_input -> 'scored_stages'::text)) = 'array'::text) AND (jsonb_typeof((current_fallback_input -> 'selected_stage_index'::text)) = ANY (ARRAY['number'::text, 'null'::text])) AND
CASE (current_fallback_input ->> 'completion'::text)
    WHEN 'exhausted'::text THEN (jsonb_typeof((current_fallback_input -> 'terminal_inventory'::text)) = 'object'::text)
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
    file_member_id bytea CHECK (octet_length(file_member_id) = 32) NOT NULL,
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
    file_member_id bytea CHECK (octet_length(file_member_id) = 32) NOT NULL,
    work_id uuid NOT NULL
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
    identification_pending jsonb,
    local_catalog_result jsonb,
    failed_local_comparisons jsonb DEFAULT '{}' NOT NULL CHECK (jsonb_typeof(failed_local_comparisons) = 'object'),
    pending_local_editions jsonb DEFAULT '{}' NOT NULL CHECK (jsonb_typeof(pending_local_editions) = 'object'),
    catalog_apply_receipt jsonb,
    high_water bigint DEFAULT 0 NOT NULL,
    current_run_id uuid,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    requested_generation bigint DEFAULT 0 NOT NULL,
    reconciled_generation bigint DEFAULT 0 NOT NULL,
    review_member_ids bytea[] DEFAULT '{}' NOT NULL,
    committed_current_artist_order bigint DEFAULT 0 CONSTRAINT incoming_matching_generatio_committed_current_artist_o_not_null NOT NULL,
    blocked_mb_scores jsonb DEFAULT '{}' NOT NULL CHECK (jsonb_typeof(blocked_mb_scores) = 'object'),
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
    mb_operation_id uuid,
    mb_attempt integer,
    mb_checkpoint jsonb,
    CONSTRAINT library_artwork_delivery_media_check CHECK ((
        (mb_checkpoint IS NULL AND mb_operation_id IS NULL AND mb_attempt IS NULL)
        OR (jsonb_typeof(mb_checkpoint) = 'object'
            AND mb_checkpoint - ARRAY['stage','outcome','version','config','policy','front','caa','original','remaining'] = '{}'::jsonb
            AND mb_checkpoint->>'config' ~ '^[0-9a-f]{64}$'
            AND mb_checkpoint->>'policy' ~ '^[0-9a-f]{64}$'
            AND mb_checkpoint->>'front' ~ '^[0-9a-f]{64}$'
            AND mb_checkpoint->>'caa' IN ('unvisited','absent','unresolved')
            AND (mb_checkpoint->>'original' = '' OR mb_checkpoint->>'original' ~ '^[0-9a-f]{64}$')
            AND jsonb_typeof(mb_checkpoint->'remaining') = 'number'
            AND mb_checkpoint->>'remaining' ~ '^[1-9][0-9]{0,4}$'
            AND job_args->'gallery_retry' IS NULL
            AND mb_operation_id IS NOT NULL AND mb_attempt > 0
            AND ((mb_checkpoint->>'stage' = 'waiting' AND mb_checkpoint->>'outcome' = 'pending' AND mb_checkpoint->>'version' = '')
                OR (mb_checkpoint->>'stage' IN ('ready','resume','done')
                    AND ((mb_checkpoint->>'outcome' = 'failure' AND mb_checkpoint->>'version' = '')
                        OR (mb_checkpoint->>'outcome' = 'success' AND mb_checkpoint->>'version' ~ '^[0-9a-f]{64}$')))))
    ) IS TRUE),
    CONSTRAINT library_artwork_delivery_job_kind_check CHECK ((job_kind = ANY (ARRAY['library_artist_photo_v1'::text, 'library_edition_artwork_v1'::text]))),
    CONSTRAINT library_artwork_delivery_priority_check CHECK (((priority >= 1) AND (priority <= 4))),
    CONSTRAINT library_artwork_front_preparation CHECK (((NOT front_prepared) OR front_attempted)),
    CONSTRAINT library_artwork_gallery_cursor CHECK (((gallery_cursor >= '-1'::integer) AND ((gallery_image_ids IS NOT NULL) OR (gallery_cursor = '-1'::integer)) AND ((gallery_image_ids IS NULL) OR ((jsonb_typeof(gallery_image_ids) = 'array'::text) AND (jsonb_array_length(gallery_image_ids) <= 500) AND (gallery_cursor < jsonb_array_length(gallery_image_ids)))))),
    CONSTRAINT library_artwork_gallery_selection CHECK (((selected_image_id IS NULL) = (selected_attempted_at IS NULL)))
);


--
-- Name: library_recording_search; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.library_recording_search (
    request_id uuid DEFAULT gen_random_uuid() PRIMARY KEY,
    operation_id uuid NOT NULL UNIQUE,
    intent jsonb NOT NULL,
    provider_id uuid NOT NULL,
    provider_source_id uuid NOT NULL,
    configuration_identity text NOT NULL,
    cache_key text NOT NULL
);


--
-- Name: library_recording_search_result; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.library_recording_search_result (
    request_id uuid NOT NULL REFERENCES public.library_recording_search(request_id),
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
    matching_review jsonb,
    matching_review_receipt text,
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
    request_id uuid NOT NULL,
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
    revision bigint DEFAULT 1 NOT NULL CHECK (revision > 0)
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
    recheck_job_id bigint,
    recheck_claimed boolean DEFAULT false NOT NULL,
    CONSTRAINT matching_apply_recheck_owner CHECK (NOT recheck_claimed OR recheck_job_id IS NOT NULL),
    group_id uuid NOT NULL,
    parent_run_id uuid,
    evaluation_revision text NOT NULL,
    apply_operation_id uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    schema_version integer NOT NULL,
    CONSTRAINT matching_apply_request_evaluation_revision_check CHECK ((evaluation_revision <> ''::text)),
    CONSTRAINT matching_apply_request_schema_version CHECK ((schema_version = 3))
);

CREATE UNIQUE INDEX matching_apply_recheck_job ON public.matching_apply_request (recheck_job_id) WHERE recheck_job_id IS NOT NULL;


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
    recording_probe_mbid uuid,
    recording_probe_accepted boolean DEFAULT false NOT NULL,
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
    CONSTRAINT matching_fallback_request_registration_kind_check CHECK ((kind = ANY (ARRAY['provider_release_search'::text, 'provider_recording_search'::text, 'provider_release_lookup'::text]))),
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
    failed_comparisons jsonb DEFAULT '{}'::jsonb NOT NULL CHECK (jsonb_typeof(failed_comparisons) = 'object'),
    id uuid NOT NULL,
    identification_pending jsonb,
    local_apply_operation_id uuid NOT NULL,
    state text NOT NULL,
    next_recheck_at timestamp with time zone NOT NULL,
    incumbent_snapshot jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    publication_progress bigint DEFAULT 0 NOT NULL,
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
    media_variant_id bytea CHECK (octet_length(media_variant_id) = 32) NOT NULL,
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
    pending_artist_decision jsonb,
    CONSTRAINT matching_run_pending_artist_decision_check CHECK (pending_artist_decision IS NULL OR (
        state IN ('queued','running','waiting_provider') AND quiesced_at IS NULL AND current_river_job_id IS NOT NULL
        AND jsonb_typeof(pending_artist_decision)='object'
        AND pending_artist_decision @> '{"version":1}'::jsonb
        AND jsonb_exists_all(pending_artist_decision, ARRAY['run_id','group_id','attempt','generation','phase_revision','authority_revision','recovery_version',
            'calculation_order','automatic_score_key','outcome','group_decision','decision_reason','assignments'])
    )),
    CONSTRAINT matching_run_active_claim_complete CHECK ((((active_river_job_id IS NULL) AND (active_river_attempt IS NULL) AND (active_execution_epoch IS NULL)) OR ((active_river_job_id IS NOT NULL) AND (active_river_attempt IS NOT NULL) AND (active_execution_epoch IS NOT NULL)))),
    CONSTRAINT matching_run_execution_epoch_check CHECK ((execution_epoch >= 0)),
    CONSTRAINT matching_run_fence_version_check CHECK ((fence_version = ANY (ARRAY[1, 2]))),
    CONSTRAINT matching_run_grouping_epoch_check CHECK ((grouping_epoch >= 0)),
    CONSTRAINT matching_run_grouping_revision_check CHECK ((grouping_revision >= 0)),
    CONSTRAINT matching_run_immutable_plan_check CHECK ((jsonb_typeof(immutable_plan) = 'object'::text)),
    CONSTRAINT matching_run_plan_admission_key_check CHECK ((length(btrim(plan_admission_key)) > 0)),
    CONSTRAINT matching_run_plan_digest_check CHECK ((octet_length(plan_digest) = 32)),
    CONSTRAINT matching_run_provider_configuration_identity_check CHECK ((length(btrim(provider_configuration_identity)) > 0)),
    CONSTRAINT matching_run_provider_wake_generation_check CHECK ((provider_wake_generation >= 0)),
    CONSTRAINT matching_run_quiescence_has_no_active_owner CHECK (((quiesced_at IS NULL) OR ((active_river_job_id IS NULL) AND (active_river_attempt IS NULL) AND (active_execution_epoch IS NULL)))),
    CONSTRAINT matching_run_state_check CHECK ((state = ANY (ARRAY['queued'::text, 'running'::text, 'waiting_provider'::text, 'waiting_policy'::text, 'succeeded'::text, 'failed'::text])))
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
    applied_operation_id uuid,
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
    applied_operation_id uuid,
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
-- Name: media_probe_result; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.media_probe_result (
    id uuid PRIMARY KEY,
    source_sha256 bytea,
    size_bytes bigint NOT NULL,
    analysis_policy_version integer NOT NULL,
    ffprobe_version text NOT NULL,
    ffprobe_json jsonb NOT NULL,
    observed_tags jsonb NOT NULL,
    inspected_at timestamp with time zone NOT NULL,
    applied_operation_id uuid,
    audio_stream_count integer,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT media_probe_result_source_unique UNIQUE (source_sha256, id),
    CONSTRAINT media_probe_result_size_not_negative CHECK (size_bytes >= 0),
    CONSTRAINT media_probe_result_analysis_policy_version_positive CHECK (analysis_policy_version >= 1),
    CONSTRAINT media_probe_result_ffprobe_version_not_empty CHECK (ffprobe_version <> ''),
    CONSTRAINT media_probe_result_audio_stream_count_nonnegative CHECK (audio_stream_count >= 0),
    CONSTRAINT media_probe_result_observed_tags_object CHECK (jsonb_typeof(observed_tags) = 'object')
);

-- A detached partial analysis outlives its work and never becomes a variant.
CREATE TABLE public.source_retained_analysis (
    work_id uuid PRIMARY KEY,
    probe_result_id uuid,
    metadata_result_id uuid,
    fingerprint_result_id uuid,
    CHECK (num_nonnulls(probe_result_id, metadata_result_id, fingerprint_result_id) > 0)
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
    CONSTRAINT media_probe_cache_ffprobe_version_hash_check CHECK ((ffprobe_version_sha256 = sha256(convert_to(ffprobe_version, 'UTF8')))),
    CONSTRAINT media_probe_cache_ffprobe_version_check CHECK ((ffprobe_version <> ''::text))
);


--
-- Name: media_variant; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.media_variant (
    size_bytes bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    source_sha256 bytea NOT NULL,
    sha256_calculated_at timestamp with time zone NOT NULL,
    sha256_algorithm text NOT NULL,
    sha256_applied_operation_id uuid,
    CONSTRAINT media_variant_sha256_length CHECK (octet_length(source_sha256) = 32),
    CONSTRAINT media_variant_sha256_provenance CHECK (sha256_algorithm <> ''),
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
    CONSTRAINT operation_library_deletion_residual_subset CHECK (
        kind <> 'delete_library_v1' OR (
            (input_snapshot->'scope'->'publication_ids') @> (input_snapshot->'residual_publication_ids')
            AND (state <> 'succeeded' OR input_snapshot->'residual_publication_ids' = '[]'::jsonb)
        ) IS TRUE
    ),
    CONSTRAINT operation_library_deletion_shape CHECK (((kind <> 'delete_library_v1'::text) OR (((target_installation_id IS NULL) AND (target_source_root_id IS NULL) AND (target_source_location_id IS NULL) AND (source_analysis_mode IS NULL) AND (target_work_id IS NULL) AND (target_step IS NULL) AND (provider_source_id IS NULL) AND (provider_configuration_identity IS NULL) AND (provider_cache_key IS NULL) AND (provider_explicit_refresh IS FALSE) AND (jsonb_typeof(input_snapshot) = 'object'::text) AND (input_snapshot ?& ARRAY['schema_version'::text, 'scope'::text, 'scope_digest'::text, 'confirmation_digest'::text, 'ownership_witnesses'::text, 'residual_publication_ids'::text, 'dependencies'::text]) AND ((input_snapshot - ARRAY['schema_version'::text, 'scope'::text, 'scope_digest'::text, 'confirmation_digest'::text, 'ownership_witnesses'::text, 'residual_publication_ids'::text, 'dependencies'::text]) = '{}'::jsonb) AND ((input_snapshot ->> 'schema_version'::text) = '2'::text) AND (jsonb_typeof((input_snapshot -> 'scope'::text)) = 'object'::text) AND (jsonb_typeof((input_snapshot -> 'dependencies'::text)) = 'object'::text) AND (jsonb_typeof((input_snapshot -> 'ownership_witnesses'::text)) = 'array'::text) AND (jsonb_typeof((input_snapshot -> 'residual_publication_ids'::text)) = 'array'::text) AND (length((input_snapshot ->> 'scope_digest'::text)) = 64) AND ((input_snapshot ->> 'scope_digest'::text) ~ '^[0-9a-f]{64}$'::text) AND (length((input_snapshot ->> 'confirmation_digest'::text)) = 64) AND ((input_snapshot ->> 'confirmation_digest'::text) ~ '^[0-9a-f]{64}$'::text)) IS TRUE))),
    CONSTRAINT operation_library_deletion_target_shape CHECK (
        kind <> 'delete_library_v1' OR (
            jsonb_typeof(input_snapshot->'scope'->'publication_ids') = 'array'
            AND jsonb_typeof(input_snapshot->'scope'->'manual_receipt_request_ids') = 'array'
            AND input_snapshot->'scope'->>'dependency_digest' ~ '^[0-9a-f]{64}$'
            AND CASE input_snapshot->'scope'->>'kind'
                WHEN 'artist' THEN (
                    (input_snapshot->'scope') ?& ARRAY['kind','artist_id','artist_release_ids','artist_reference_release_ids','warning_release_ids','publication_ids','manual_receipt_request_ids','dependency_digest']
                    AND (input_snapshot->'scope') - ARRAY['kind','artist_id','artist_release_ids','artist_reference_release_ids','warning_release_ids','publication_ids','manual_receipt_request_ids','dependency_digest'] = '{}'::jsonb
                    AND input_snapshot->'scope'->>'artist_id' ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                    AND jsonb_typeof(input_snapshot->'scope'->'artist_release_ids') = 'array'
                    AND jsonb_typeof(input_snapshot->'scope'->'artist_reference_release_ids') = 'array'
                    AND jsonb_typeof(input_snapshot->'scope'->'warning_release_ids') = 'array'
                )
                ELSE (
                    input_snapshot->'scope'->>'kind' IN ('publication','release')
                    AND (input_snapshot->'scope') ?& ARRAY['kind','release_id','publication_ids','manual_receipt_request_ids','dependency_digest']
                    AND (input_snapshot->'scope') - ARRAY['kind','release_id','publication_ids','manual_receipt_request_ids','dependency_digest'] = '{}'::jsonb
                    AND input_snapshot->'scope'->>'release_id' ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                    AND (input_snapshot->'scope'->>'kind' = 'release' OR (
                        CASE WHEN jsonb_typeof(input_snapshot->'scope'->'publication_ids') = 'array'
                            THEN jsonb_array_length(input_snapshot->'scope'->'publication_ids') = 1 ELSE false END
                        AND input_snapshot->'scope'->'manual_receipt_request_ids' = '[]'::jsonb
                    ))
                )
            END
        ) IS TRUE
    ),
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
    musicbrainz_attempts integer DEFAULT 0 NOT NULL CHECK (musicbrainz_attempts BETWEEN 0 AND 3),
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
    media_variant_id bytea CHECK (octet_length(media_variant_id) = 32) NOT NULL,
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
    pending_release_mbids jsonb DEFAULT '[]' NOT NULL CHECK (jsonb_typeof(pending_release_mbids) = 'array'),
    release_hints jsonb NOT NULL,
    content_revision bigint NOT NULL,
    last_verified_at timestamp with time zone NOT NULL,
    receipt_capture_count bigint DEFAULT 0 NOT NULL,
    CONSTRAINT provider_artist_discography_configuration_identity_check CHECK ((length(btrim(configuration_identity)) > 0)),
    CONSTRAINT provider_artist_discography_membership_check CHECK (((content_revision > 0) AND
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
    decision_origin text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    binding_provider_key text NOT NULL,
    binding_entity_kind text GENERATED ALWAYS AS ('artist'::text) STORED NOT NULL,
    binding_requires_live boolean GENERATED ALWAYS AS (true) STORED NOT NULL,
    CONSTRAINT provider_local_artist_check CHECK ((method = 'manual' AND decision_origin IS NULL) OR (method = 'automatic' AND decision_origin IS NOT NULL AND decision_origin IN ('matching', 'local_fallback'))),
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
    decision_origin text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    binding_provider_key text NOT NULL,
    binding_entity_kind text GENERATED ALWAYS AS ('recording'::text) STORED NOT NULL,
    binding_requires_live boolean GENERATED ALWAYS AS (true) STORED NOT NULL,
    CONSTRAINT provider_local_recording_check CHECK ((method = 'manual' AND decision_origin IS NULL) OR (method = 'automatic' AND decision_origin IS NOT NULL AND decision_origin IN ('matching', 'local_fallback'))),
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
    decision_origin text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    binding_provider_key text NOT NULL,
    binding_entity_kind text GENERATED ALWAYS AS ('release'::text) STORED NOT NULL,
    binding_requires_live boolean GENERATED ALWAYS AS (true) STORED NOT NULL,
    CONSTRAINT provider_local_release_check CHECK ((method = 'manual' AND decision_origin IS NULL) OR (method = 'automatic' AND decision_origin IS NOT NULL AND decision_origin IN ('matching', 'local_fallback'))),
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
    decision_origin text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    binding_release_id uuid NOT NULL,
    binding_provider_key text NOT NULL,
    binding_entity_kind text GENERATED ALWAYS AS ('release'::text) STORED NOT NULL,
    binding_requires_live boolean GENERATED ALWAYS AS (true) STORED NOT NULL,
    CONSTRAINT provider_local_track_check CHECK ((method = 'manual' AND decision_origin IS NULL) OR (method = 'automatic' AND decision_origin IS NOT NULL AND decision_origin IN ('matching', 'local_fallback'))),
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
    CONSTRAINT provider_musicbrainz_enrichment_predecessor_kind_check CHECK ((predecessor_kind = ANY (ARRAY['discography'::text, 'release_group'::text, 'release'::text])))
);


--
-- Name: provider_musicbrainz_server_cooldown; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.provider_musicbrainz_server_cooldown (
    server_sha256 bytea PRIMARY KEY CHECK (octet_length(server_sha256) = 32),
    retry_after timestamptz NOT NULL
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
    CONSTRAINT publication_automatic_album_local_layout_check CHECK (((local_layout IS NULL) OR
    ((local_layout @> '{"recovered_musicbrainz":true}' AND local_layout ?& ARRAY['group_id','group_revision','authority_revision','outage_run_id','generation','high_water','decision_digest']
        AND jsonb_array_length(jsonb_path_query_array(scope, '$[*] ? (exists (@.provider_edition) && exists (@.sources))'))=jsonb_array_length(scope)) IS TRUE) OR (((jsonb_typeof(local_layout) = 'object'::text) AND (jsonb_typeof((local_layout -> 'layout_target'::text)) = 'object'::text) AND ((local_layout -> 'layout_target'::text) ?& ARRAY['schema_version'::text, 'target'::text, 'captures'::text, 'grouping_revision'::text, 'pair_threshold'::text]) AND (jsonb_typeof((local_layout -> 'catalog_digest'::text)) = 'string'::text) AND ((local_layout ->> 'catalog_digest'::text) ~ '^[0-9a-f]{64}$'::text) AND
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
    planner_wake_generation uuid,
    mb_operation_id uuid,
    mb_attempt integer,
    mb_checkpoint jsonb,
    CONSTRAINT publication_automatic_album_cover_demand_media_check CHECK ((
        (mb_checkpoint IS NULL AND mb_operation_id IS NULL AND mb_attempt IS NULL)
        OR (jsonb_typeof(mb_checkpoint) = 'object'
            AND mb_checkpoint - ARRAY['stage','outcome','version','config','policy','front','caa','original','remaining'] = '{}'::jsonb
            AND mb_checkpoint->>'config' ~ '^[0-9a-f]{64}$'
            AND mb_checkpoint->>'policy' ~ '^[0-9a-f]{64}$'
            AND mb_checkpoint->>'front' ~ '^[0-9a-f]{64}$'
            AND mb_checkpoint->>'caa' IN ('unvisited','absent','unresolved')
            AND (mb_checkpoint->>'original' = '' OR mb_checkpoint->>'original' ~ '^[0-9a-f]{64}$')
            AND jsonb_typeof(mb_checkpoint->'remaining') = 'number'
            AND mb_checkpoint->>'remaining' ~ '^[1-9][0-9]{0,4}$'
            AND job_id IS NOT NULL AND NOT exhausted AND NOT fallback
            AND mb_operation_id IS NOT NULL AND mb_attempt > 0
            AND ((mb_checkpoint->>'stage' = 'waiting' AND mb_checkpoint->>'outcome' = 'pending' AND mb_checkpoint->>'version' = '')
                OR (mb_checkpoint->>'stage' IN ('ready','resume')
                    AND ((mb_checkpoint->>'outcome' = 'failure' AND mb_checkpoint->>'version' = '')
                        OR (mb_checkpoint->>'outcome' = 'success' AND mb_checkpoint->>'version' ~ '^[0-9a-f]{64}$')))))
    ) IS TRUE),
    CONSTRAINT publication_automatic_album_cover_demand_job_id_check CHECK (((job_id IS NULL) OR (job_id > 0)))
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
    river_attempted_at timestamptz,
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
    lookup_key text NOT NULL CHECK (lookup_key ~ '^[0-9a-f]{64}$'),
    result_version bigint DEFAULT 1 NOT NULL CHECK (result_version > 0),
    position_id uuid NOT NULL,
    outcome text NOT NULL,
    lyrics text,
    lyrics_sha256 bytea,
    plain_lyrics text,
    plain_sha256 bytea,
    CONSTRAINT publication_first_lyrics_result_plain_check CHECK (
        (plain_lyrics IS NULL AND plain_sha256 IS NULL) OR
        (outcome IN ('found','no_synced_lyrics') AND plain_lyrics IS NOT NULL AND plain_lyrics <> ''
            AND plain_sha256 IS NOT NULL AND octet_length(plain_sha256) = 32)),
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
    source_authority_revision uuid,
    association_id uuid,
    canonical_source_sha256 bytea,
    lookup jsonb,
    source_tags jsonb,
    metadata_intent jsonb,
    metadata_result jsonb,
    state text NOT NULL,
    operation_id uuid,
    source text DEFAULT ''::text NOT NULL,
    lyrics text DEFAULT ''::text NOT NULL,
    sha256 text DEFAULT ''::text NOT NULL,
    warning_code text DEFAULT ''::text NOT NULL,
    safe_error text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT publication_lyrics_lookup_intent CHECK (
        (metadata_intent IS NULL AND metadata_result IS NULL AND lookup_key NOT LIKE 'metadata:%'
         AND source_authority_revision IS NOT NULL AND association_id IS NOT NULL
         AND canonical_source_sha256 IS NOT NULL AND lookup IS NOT NULL AND source_tags IS NOT NULL)
        OR
        (metadata_intent IS NOT NULL AND jsonb_typeof(metadata_intent)='object'
         AND metadata_intent->>'release_id' IS NOT DISTINCT FROM release_id::text
         AND COALESCE(metadata_intent->>'position_id','') IN (position_id::text,'00000000-0000-0000-0000-000000000000')
         AND COALESCE(metadata_intent->>'provider_release_id','') ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'
         AND metadata_intent - ARRAY['release_id','position_id','provider_release_id'] = '{}'::jsonb
         AND lookup_key ~ '^metadata:[0-9a-f]{64}$'
         AND source_authority_revision IS NULL AND association_id IS NULL
         AND canonical_source_sha256 IS NULL AND lookup IS NULL AND source_tags IS NULL
         AND source='' AND lyrics='' AND sha256=''
         AND (state='ready')=(metadata_result IS NOT NULL)
         AND (metadata_result IS NULL OR (jsonb_typeof(metadata_result)='object'
              AND NOT (metadata_result ? 'input_digest')
              AND ((metadata_result @> '{"source":"none","lyrics":"","sha256":""}'
                    AND COALESCE(metadata_result->>'warning_code','invalid') IN ('','lyrics_instrumental'))
                   OR (metadata_result @> '{"source":"lrclib","warning_code":""}'
                       AND COALESCE(metadata_result->>'lyrics','')<>''
                       AND COALESCE(metadata_result->>'sha256','') ~ '^[0-9a-f]{64}$'))
              AND ((COALESCE(metadata_result->>'lookup_key','') ~ '^[0-9a-f]{64}$'
                    AND NOT (metadata_result ? 'keep_current'))
                   OR (metadata_result @> '{"keep_current":true,"source":"none","lyrics":"","sha256":"","warning_code":""}'
                       AND NOT (metadata_result ? 'lookup_key')
                       AND COALESCE((metadata_result->>'measured_duration')::numeric,0)>0))))
         AND ((state='failed' AND warning_code<>'' AND safe_error<>'')
              OR (state<>'failed' AND warning_code='' AND safe_error='')))
    ),
    CONSTRAINT publication_lyrics_lookup_owner CHECK ((state='ready') = (operation_id IS NULL)),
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
    release_revision bigint DEFAULT 0 NOT NULL,
    CONSTRAINT publication_namespace_claim_canonical_key_check CHECK ((canonical_key <> ''::text)),
    CONSTRAINT publication_namespace_claim_digest_size_check CHECK ((octet_length(key_digest) = 32)),
    CONSTRAINT publication_namespace_claim_node_kind_check CHECK ((node_kind = ANY (ARRAY['file'::text, 'dir'::text]))),
    CONSTRAINT publication_namespace_claim_owner_scope_check CHECK ((((owner_position_id IS NOT NULL) AND (directory_scope_key IS NULL)) OR ((owner_position_id IS NULL) AND (directory_scope_key IS NOT NULL) AND (directory_scope_key <> ''::text)))),
    CONSTRAINT publication_namespace_claim_relative_path_check CHECK ((relative_path <> ''::text))
);


--
-- Name: publication_namespace_parent_revision; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.publication_namespace_parent_revision (
    epoch uuid NOT NULL,
    parent_digest bytea NOT NULL CHECK (octet_length(parent_digest) = 32),
    revision bigint NOT NULL CHECK (revision > 0),
    PRIMARY KEY (epoch, parent_digest)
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
    media_variant_id bytea CHECK (octet_length(media_variant_id) = 32) NOT NULL,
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
    prepared_aborted boolean DEFAULT false NOT NULL,
    payload_file_name text,
    payload_size_bytes bigint,
    payload_mtime timestamp with time zone,
    payload_sha256 text,
    CONSTRAINT publication_workspace_application_attempt_check CHECK ((application_attempt > 0)),
    CONSTRAINT publication_workspace_cleanup_phase CHECK (((cleanup_phase = ANY (ARRAY['pending'::text, 'payload_unlink'::text, 'marker_unlink'::text])) AND ((cleanup_phase <> 'payload_unlink'::text) OR (payload_file_name IS NOT NULL)))),
    CONSTRAINT publication_workspace_kind_check CHECK ((kind = ANY (ARRAY['ordinary'::text, 'prepared'::text]))),
    CONSTRAINT publication_workspace_marker_checkpoint CHECK ((((marker_size_bytes IS NULL) AND (marker_mtime IS NULL)) OR (directory_created AND (marker_size_bytes IS NOT NULL) AND (marker_size_bytes >= 0) AND (marker_mtime IS NOT NULL)))),
    CONSTRAINT publication_workspace_prepared_abort CHECK ((NOT prepared_aborted OR (kind = 'prepared' AND directory_created AND marker_size_bytes IS NOT DISTINCT FROM 0 AND marker_mtime IS NOT NULL AND isfinite(marker_mtime)))),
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
    ELSE ((manual_failure_reason = 'automatic_album_manual_source_required'::text) AND (manual_failure_release_id IS NOT NULL) AND (manual_failure_position_id IS NOT NULL) AND (completed_at IS NOT NULL) AND (NOT failed) AND (artwork_failure_reason IS NULL) AND (lyrics_failure_release_id IS NULL))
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
    work_retired boolean DEFAULT false NOT NULL,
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
    success_sha_variant_id bytea CHECK (octet_length(success_sha_variant_id) = 32),
    success_probe_result_id uuid,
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
    CONSTRAINT source_analysis_step_result_matches_step CHECK ((((success_sha_variant_id IS NULL) OR (step = 'sha256'::text)) AND ((success_probe_result_id IS NULL) OR (step = 'probe'::text)) AND ((success_fingerprint_result_id IS NULL) OR (step = 'fingerprint'::text)) AND ((success_metadata_result_id IS NULL) OR (step = 'metadata'::text)))),
    CONSTRAINT source_analysis_step_reuse_origin_shape CHECK (((state <> 'succeeded'::text) OR (success_reuse_origin IS NOT NULL))),
    CONSTRAINT source_analysis_step_skip_shape CHECK ((((state = 'skipped'::text) AND (skip_reason IS NOT NULL) AND (skip_reason <> ''::text)) OR ((state <> 'skipped'::text) AND (skip_reason IS NULL)))),
    CONSTRAINT source_analysis_step_state_check CHECK ((state = ANY (ARRAY['not_requested'::text, 'pending'::text, 'queued'::text, 'running'::text, 'succeeded'::text, 'failed'::text, 'skipped'::text]))),
    CONSTRAINT source_analysis_step_step_attempt_check CHECK ((step_attempt >= 0)),
    CONSTRAINT source_analysis_step_step_check CHECK ((step = ANY (ARRAY['sha256'::text, 'probe'::text, 'fingerprint'::text, 'metadata'::text]))),
    CONSTRAINT source_analysis_step_success_has_result CHECK (((state <> 'succeeded'::text) OR ((step = 'sha256'::text) AND (success_sha_variant_id IS NOT NULL)) OR ((step = 'probe'::text) AND (success_probe_result_id IS NOT NULL)) OR ((step = 'fingerprint'::text) AND (success_fingerprint_result_id IS NOT NULL)) OR ((step = 'metadata'::text) AND (success_metadata_result_id IS NOT NULL)))),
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
    media_variant_id bytea CHECK (octet_length(media_variant_id) = 32) NOT NULL,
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
    evidence jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT transaction_timestamp() NOT NULL,
    CONSTRAINT source_cleanup_root_abandonment_confirmed_location_count_check CHECK ((confirmed_location_count >= 0)),
    CONSTRAINT source_cleanup_root_abandonment_confirmed_path_check CHECK ((btrim(confirmed_path) <> ''::text)),
    CONSTRAINT source_cleanup_root_abandonment_evidence_check CHECK (((jsonb_typeof(evidence) = 'object'::text) AND (evidence <> '{}'::jsonb)))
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
    media_variant_id bytea CHECK (octet_length(media_variant_id) = 32),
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
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT source_scan_candidate_relative_path_not_empty CHECK ((relative_path <> ''::text)),
    CONSTRAINT source_scan_candidate_size_not_negative CHECK ((size_bytes >= 0))
);


--
-- Name: source_work_variant_identity; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.source_work_variant_identity (
    work_id uuid NOT NULL,
    media_variant_id bytea CHECK (octet_length(media_variant_id) = 32) NOT NULL,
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
    source_sha256 bytea NOT NULL,
    source_filename text,
    source_probe_result_id uuid NOT NULL,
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
    metadata_provider_id uuid,
    metadata_release_id uuid,
    metadata_track_id uuid,
    CONSTRAINT track_publication_metadata_source_check CHECK (
        num_nonnulls(metadata_provider_id, metadata_release_id, metadata_track_id) IN (0, 3)
        AND '00000000-0000-0000-0000-000000000000'::uuid NOT IN (metadata_provider_id, metadata_release_id, metadata_track_id)
    ),
    CONSTRAINT track_publication_actual_assets_object_check CHECK ((jsonb_typeof(actual_assets) = 'object'::text)),
    CONSTRAINT track_publication_actual_audio_object_check CHECK ((jsonb_typeof(actual_audio) = 'object'::text)),
    CONSTRAINT track_publication_actual_metadata_object_check CHECK ((jsonb_typeof(actual_metadata) = 'object'::text)),
    CONSTRAINT track_publication_cover_embedding_projection_check CHECK (
        cover_embedding IS NULL OR (
            jsonb_typeof(cover_embedding) = 'object'
            AND cover_embedding - ARRAY[
                'generation', 'receipt_release_id', 'receipt_revision', 'receipt_mode',
                'requested_generation', 'requested_sha256', 'outcome', 'warning_code',
                'embedded_sha256', 'embedded_mime', 'embedded_size'
            ] = '{}'::jsonb
            AND cover_embedding->'generation' = to_jsonb(generation)
            AND generation <> '00000000-0000-0000-0000-000000000000'::uuid
            AND cover_embedding->>'receipt_release_id' ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
            AND cover_embedding->>'receipt_release_id' <> '00000000-0000-0000-0000-000000000000'
            AND jsonb_typeof(cover_embedding->'receipt_revision') = 'number'
            AND cover_embedding->>'receipt_revision' ~ '^[1-9][0-9]*$'
            AND cover_embedding->>'receipt_mode' IN ('automatic', 'manual')
            AND cover_embedding->>'requested_generation' ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
            AND cover_embedding->>'requested_generation' <> '00000000-0000-0000-0000-000000000000'
            AND jsonb_typeof(cover_embedding->'requested_sha256') = 'string'
            AND cover_embedding->>'requested_sha256' ~ '^[0-9a-f]{64}$'
            AND CASE cover_embedding->>'outcome'
                WHEN 'verified' THEN
                    cover_embedding->>'warning_code' = ''
                    AND jsonb_typeof(cover_embedding->'embedded_sha256') = 'string'
                    AND cover_embedding->>'embedded_sha256' ~ '^[0-9a-f]{64}$'
                    AND cover_embedding->>'embedded_mime' = 'image/png'
                    AND jsonb_typeof(cover_embedding->'embedded_size') = 'number'
                    AND cover_embedding->>'embedded_size' ~ '^[1-9][0-9]*$'
                ELSE
                    NOT (cover_embedding ?| ARRAY['embedded_sha256', 'embedded_mime', 'embedded_size'])
                    AND CASE cover_embedding->>'outcome'
                        WHEN 'write_failed' THEN cover_embedding->>'warning_code' = 'cover_write_failed'
                        WHEN 'read_failed' THEN cover_embedding->>'warning_code' = 'cover_read_failed'
                        WHEN 'mismatch' THEN cover_embedding->>'warning_code' = 'cover_mismatch'
                        WHEN 'absent_after_interruption' THEN cover_embedding->>'warning_code' = 'cover_absent_after_interruption'
                        WHEN 'preparation_failed' THEN cover_embedding->>'warning_code' IN
                            ('unsupported_source', 'decode_failed', 'derivative_failed', 'source_unavailable')
                        ELSE false
                    END
            END
        ) IS TRUE
    ),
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
    media_variant_id bytea CHECK (octet_length(media_variant_id) = 32) NOT NULL,
    selected boolean DEFAULT false NOT NULL,
    compatible boolean DEFAULT true NOT NULL,
    decision_method text NOT NULL,
    decision_origin text,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    source_metadata_result_id uuid,
    CONSTRAINT track_source_check CHECK ((decision_method = 'manual' AND decision_origin IS NULL) OR (decision_method = 'automatic' AND decision_origin IS NOT NULL AND decision_origin IN ('matching', 'local_fallback'))),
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
    ADD CONSTRAINT library_recording_search_result_pkey PRIMARY KEY (request_id);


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
    ADD CONSTRAINT manual_picker_search_result_pkey PRIMARY KEY (request_id);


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
    ADD CONSTRAINT media_variant_pkey PRIMARY KEY (source_sha256);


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

CREATE INDEX artist_search_probe ON public.source_analysis_step USING btree (success_probe_result_id) WHERE (success_probe_result_id IS NOT NULL);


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

CREATE INDEX operation_matching_apply_waiting_local_idx ON public.operation (id)
    WHERE kind='matching_apply_v1' AND state='running' AND stage='waiting_local' AND river_job_id IS NULL;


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

CREATE INDEX provider_release_artist_credit_present_idx
    ON public.provider_release_artist_credit (provider_id, artist_id, release_id) WHERE present;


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

CREATE INDEX library_artwork_media_wait_idx ON public.library_artwork_delivery (mb_operation_id, mb_attempt) WHERE mb_checkpoint->>'stage' = 'waiting';
CREATE INDEX publication_cover_media_wait_idx ON public.publication_automatic_album_cover_demand (mb_operation_id, mb_attempt) WHERE mb_checkpoint->>'stage' = 'waiting';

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

CREATE UNIQUE INDEX publication_lyrics_lookup_metadata_position ON public.publication_lyrics_lookup (position_id)
    WHERE metadata_intent IS NOT NULL;

CREATE UNIQUE INDEX publication_lyrics_lookup_operation_id_key ON public.publication_lyrics_lookup USING btree (operation_id);


--
-- Name: publication_namespace_claim_owner_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX publication_namespace_claim_owner_idx ON public.publication_namespace_claim USING btree (owner_position_id);

-- Escape the bytea input's only special character so the digest hashes the
-- exact database text bytes (independently of path length or collation).
CREATE UNIQUE INDEX publication_namespace_claim_path_unique ON public.publication_namespace_claim
    USING btree (epoch, sha256(replace(relative_path COLLATE "C", chr(92), repeat(chr(92), 2))::bytea));

CREATE INDEX publication_namespace_claim_parent_idx ON public.publication_namespace_claim
    USING btree (epoch, sha256(replace(regexp_replace(relative_path COLLATE "C", '(^|/)[^/]*$', ''), chr(92), repeat(chr(92), 2))::bytea));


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

CREATE INDEX source_analysis_work_detached_idx ON public.source_analysis_work (source_root_id, id) WHERE current_location_id IS NULL;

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
-- Name: library_recording_search library_recording_search_provider_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.library_recording_search
    ADD CONSTRAINT library_recording_search_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES public.provider(id);


--
-- Name: library_recording_search library_recording_search_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.library_recording_search
    ADD CONSTRAINT library_recording_search_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id);


--
-- Name: local_release local_release_primary_artist_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.local_release
    ADD CONSTRAINT local_release_primary_artist_id_fkey FOREIGN KEY (primary_artist_id) REFERENCES public.local_artist(id) ON DELETE RESTRICT;



--
-- Name: manual_matching_admission manual_matching_admission_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_matching_admission
    ADD CONSTRAINT manual_matching_admission_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.matching_run(id) ON DELETE CASCADE;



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
-- Name: manual_picker_search manual_picker_search_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_picker_search
    ADD CONSTRAINT manual_picker_search_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id);


--
-- Name: manual_picker_search_result manual_picker_search_result_request_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.manual_picker_search_result
    ADD CONSTRAINT manual_picker_search_result_request_id_fkey FOREIGN KEY (request_id) REFERENCES public.manual_picker_search(request_id);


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
-- Name: matching_run matching_run_provider_source_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.matching_run
    ADD CONSTRAINT matching_run_provider_source_id_fkey FOREIGN KEY (provider_source_id) REFERENCES public.provider_source(id) ON DELETE RESTRICT;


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
    ADD CONSTRAINT media_probe_cache_result_id_fkey FOREIGN KEY (source_sha256, result_id) REFERENCES public.media_probe_result(source_sha256, id) ON DELETE RESTRICT;

ALTER TABLE ONLY public.media_probe_result
    ADD CONSTRAINT media_probe_result_source_sha256_fkey FOREIGN KEY (source_sha256) REFERENCES public.media_variant(source_sha256) ON DELETE RESTRICT;

ALTER TABLE ONLY public.source_retained_analysis
    ADD FOREIGN KEY (probe_result_id) REFERENCES public.media_probe_result(id) ON DELETE RESTRICT,
    ADD FOREIGN KEY (metadata_result_id) REFERENCES public.media_metadata_result(id) ON DELETE RESTRICT,
    ADD FOREIGN KEY (fingerprint_result_id) REFERENCES public.media_fingerprint_result(id) ON DELETE RESTRICT;

CREATE INDEX source_retained_analysis_metadata_idx ON public.source_retained_analysis (metadata_result_id) WHERE metadata_result_id IS NOT NULL;
CREATE INDEX source_retained_analysis_fingerprint_idx ON public.source_retained_analysis (fingerprint_result_id) WHERE fingerprint_result_id IS NOT NULL;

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

-- Scheduling a walk does not establish a successful (even empty) list.
CREATE TABLE public.provider_release_group_list (
    provider_source_id uuid NOT NULL REFERENCES public.provider_source(id) ON DELETE CASCADE,
    configuration_identity text NOT NULL CHECK (btrim(configuration_identity) <> ''),
    group_mbid uuid NOT NULL,
    last_job_id bigint NOT NULL,
    last_verified_at timestamptz,
    content_revision bigint DEFAULT 0 NOT NULL,
    release_mbids jsonb DEFAULT '[]' NOT NULL CHECK (jsonb_typeof(release_mbids) = 'array'),
    pending_release_mbids jsonb DEFAULT '[]' NOT NULL CHECK (jsonb_typeof(pending_release_mbids) = 'array'),
    PRIMARY KEY (provider_source_id, configuration_identity, group_mbid),
    CHECK ((last_verified_at IS NULL AND content_revision = 0 AND release_mbids = '[]' AND pending_release_mbids = '[]')
        OR (last_verified_at IS NOT NULL AND content_revision > 0))
);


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
    ADD CONSTRAINT publication_execution_claim_operation_fkey FOREIGN KEY (operation_id, application_attempt, river_job_id) REFERENCES public.operation(id, attempt, river_job_id) ON DELETE RESTRICT DEFERRABLE INITIALLY IMMEDIATE;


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
    ADD CONSTRAINT publication_source_hold_variant_fkey FOREIGN KEY (media_variant_id) REFERENCES public.media_variant(source_sha256) ON DELETE RESTRICT;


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
-- Name: source_analysis_step source_analysis_step_success_probe_result_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_step
    ADD CONSTRAINT source_analysis_step_success_probe_result_id_fkey FOREIGN KEY (success_probe_result_id) REFERENCES public.media_probe_result(id) ON DELETE RESTRICT;


--
-- Name: source_analysis_step source_analysis_step_success_sha_variant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_step
    ADD CONSTRAINT source_analysis_step_success_sha_variant_id_fkey FOREIGN KEY (success_sha_variant_id) REFERENCES public.media_variant(source_sha256) ON DELETE RESTRICT;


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
-- Name: source_analysis_work_execution source_analysis_work_execution_work_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_analysis_work_execution
    ADD CONSTRAINT source_analysis_work_execution_work_id_fkey FOREIGN KEY (work_id) REFERENCES public.source_analysis_work(id) ON DELETE CASCADE;


--
-- Name: source_cleanup_completion source_cleanup_completion_media_variant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.source_cleanup_completion
    ADD CONSTRAINT source_cleanup_completion_media_variant_id_fkey FOREIGN KEY (media_variant_id) REFERENCES public.media_variant(source_sha256) ON DELETE CASCADE;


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
    ADD CONSTRAINT source_location_media_variant_id_fkey FOREIGN KEY (media_variant_id) REFERENCES public.media_variant(source_sha256) ON DELETE RESTRICT;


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
    ADD CONSTRAINT source_work_variant_identity_media_variant_id_fkey FOREIGN KEY (media_variant_id) REFERENCES public.media_variant(source_sha256) ON DELETE RESTRICT;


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

ALTER TABLE ONLY public.track_publication
    ADD CONSTRAINT track_publication_source_probe_fkey FOREIGN KEY (source_sha256, source_probe_result_id) REFERENCES public.media_probe_result(source_sha256, id) ON DELETE RESTRICT,
    ADD CONSTRAINT track_publication_source_sha256_fkey FOREIGN KEY (source_sha256) REFERENCES public.media_variant(source_sha256) ON DELETE RESTRICT;


--
-- Name: track_source track_source_media_variant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.track_source
    ADD CONSTRAINT track_source_media_variant_id_fkey FOREIGN KEY (media_variant_id) REFERENCES public.media_variant(source_sha256) ON DELETE RESTRICT;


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

CREATE TABLE public.track_source_visibility (
    media_variant_id bytea CHECK (octet_length(media_variant_id) = 32) PRIMARY KEY REFERENCES public.media_variant(source_sha256) ON DELETE CASCADE,
    links bigint NOT NULL CHECK (links >= 0)
);

-- Serialize admission of publication holds and cleanup owners by their two
-- independent identities. Durable ownership remains in the owner tables.
CREATE TABLE public.publication_source_lifecycle (
    identity_kind text NOT NULL CHECK (identity_kind IN ('location', 'work')),
    identity_id uuid NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    PRIMARY KEY (identity_kind, identity_id)
);

INSERT INTO public.genre_catalog (singleton) VALUES (true);
INSERT INTO public.incoming_grouping_state (singleton, revision, needs_refresh) VALUES (true, 0, true);
INSERT INTO public.publication_namespace_state (singleton, output_epoch) VALUES (true, gen_random_uuid());
-- Absent settings use the initial order MusicBrainz, Local.
CREATE TABLE public.catalog_policy (
    code text PRIMARY KEY CHECK (code IN ('musicbrainz', 'local')),
    priority integer NOT NULL CHECK (priority > 0),
    enabled boolean NOT NULL,
    search_interval_hours integer DEFAULT 720 NOT NULL CHECK (search_interval_hours BETWEEN 1 AND 2562047)
);

-- A scheduled search is independent of metadata TTL and of publication priority.
-- Ownership follows the target, including deletion during regrouping.
CREATE TABLE public.catalog_search_schedule (
    edition_reserved boolean NOT NULL DEFAULT false,
    edition_event uuid,
    edition_id uuid,
    edition_source_id uuid,
    edition_configuration text,
    edition_revision bigint,
    CHECK ((edition_event IS NULL AND edition_id IS NULL AND num_nonnulls(edition_source_id,edition_configuration,edition_revision)=0)
        OR (release_id IS NOT NULL AND edition_event IS NOT NULL AND edition_id IS NOT NULL AND
            ((code='local' AND num_nonnulls(edition_source_id,edition_configuration,edition_revision)=0)
            OR (code='musicbrainz' AND edition_source_id IS NOT NULL AND edition_configuration IS NOT NULL
                AND edition_revision IS NOT NULL AND edition_revision>0)))),
    edition_score_outcomes jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(edition_score_outcomes)='object'),
    reviewed_artist_keys text[] NOT NULL DEFAULT ARRAY[]::text[],
    pending_local_editions jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(pending_local_editions)='object'),
    code text NOT NULL CHECK (code IN ('musicbrainz','local')),
    group_id uuid REFERENCES public.incoming_group(id) ON DELETE CASCADE,
    release_id uuid REFERENCES public.local_release(id) ON DELETE CASCADE,
    CHECK (num_nonnulls(group_id, release_id)=1),
    UNIQUE (group_id,code),
    UNIQUE (release_id,code),
    first_seen_at timestamptz NOT NULL DEFAULT now(),
    last_success_at timestamptz,
    retry_after timestamptz,
    delivery_id uuid,
    mb_river_job_id bigint CHECK (mb_river_job_id IS NULL OR
        (mb_river_job_id > 0 AND code = 'musicbrainz' AND release_id IS NOT NULL AND delivery_id IS NOT NULL)),
    generation bigint,
    source_id uuid,
    configuration_identity text,
    run_id uuid,
    CHECK (delivery_id IS NULL OR retry_after IS NOT NULL)
);
CREATE INDEX catalog_search_schedule_local_edition ON public.catalog_search_schedule (edition_id)
    WHERE code='local' AND edition_id IS NOT NULL;
CREATE INDEX catalog_search_schedule_age ON public.catalog_search_schedule
    (code, (coalesce(retry_after,last_success_at,first_seen_at)), group_id) WHERE group_id IS NOT NULL;
CREATE INDEX catalog_search_schedule_delivery ON public.catalog_search_schedule (retry_after,group_id)
    WHERE delivery_id IS NOT NULL;
CREATE INDEX catalog_search_schedule_run ON public.catalog_search_schedule (run_id)
    WHERE run_id IS NOT NULL;

-- A decision owns its snapshot independently of subsequent catalog edits.
CREATE TABLE public.metadata_edition (
    release_id uuid NOT NULL REFERENCES public.local_release(id) ON DELETE CASCADE,
    position_id uuid,
    provider_id uuid NOT NULL,
    provider_release_id uuid NOT NULL,
    pinned boolean NOT NULL,
    admitted boolean NOT NULL,
    decision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    CHECK (position_id IS NULL OR (pinned AND NOT admitted)),
    UNIQUE NULLS NOT DISTINCT (release_id, position_id),
    UNIQUE (decision_id, release_id, provider_id, provider_release_id),
    position_scoped boolean GENERATED ALWAYS AS (position_id IS NOT NULL) STORED,
    UNIQUE (decision_id, position_scoped),
    UNIQUE (decision_id, position_id),
    FOREIGN KEY (position_id, release_id) REFERENCES public.release_track(id, release_id) ON DELETE CASCADE,
    FOREIGN KEY (provider_id, provider_release_id) REFERENCES public.provider_release(provider_id, id)
);
CREATE INDEX metadata_edition_source ON public.metadata_edition(provider_id, provider_release_id);

CREATE TABLE public.metadata_edition_track (
    decision_id uuid NOT NULL,
    release_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    provider_release_id uuid NOT NULL,
    position_id uuid NOT NULL,
    provider_track_id uuid NOT NULL,
    scope_position_id uuid,
    position_scoped boolean GENERATED ALWAYS AS (scope_position_id IS NOT NULL) STORED,
    CHECK (scope_position_id IS NULL OR scope_position_id=position_id),
    FOREIGN KEY (decision_id, position_scoped)
        REFERENCES public.metadata_edition(decision_id, position_scoped) ON DELETE CASCADE,
    FOREIGN KEY (decision_id, scope_position_id)
        REFERENCES public.metadata_edition(decision_id, position_id) ON DELETE CASCADE,
    PRIMARY KEY (decision_id, position_id),
    UNIQUE (decision_id, provider_track_id),
    FOREIGN KEY (decision_id, release_id, provider_id, provider_release_id)
        REFERENCES public.metadata_edition(decision_id, release_id, provider_id, provider_release_id) ON DELETE CASCADE,
    FOREIGN KEY (position_id, release_id) REFERENCES public.release_track(id, release_id) ON DELETE CASCADE,
    FOREIGN KEY (provider_id, provider_track_id, provider_release_id)
        REFERENCES public.provider_release_track(provider_id, id, release_id)
);
CREATE INDEX metadata_edition_track_source ON public.metadata_edition_track(provider_id, provider_track_id);
CREATE INDEX metadata_edition_track_position ON public.metadata_edition_track(position_id);
-- Album gaps have no row. A position pin must always have its own pair.
ALTER TABLE public.metadata_edition ADD FOREIGN KEY (decision_id, position_id)
    REFERENCES public.metadata_edition_track(decision_id, position_id) DEFERRABLE INITIALLY DEFERRED;

-- A missing pair is never evidence of freshness. Only a position created
-- after this decision may await its first binding, at most until admission.
CREATE TABLE public.metadata_edition_fresh (
    position_id uuid PRIMARY KEY REFERENCES public.release_track(id) ON DELETE CASCADE,
    decision_id uuid NOT NULL REFERENCES public.metadata_edition(decision_id) ON DELETE CASCADE
);
CREATE INDEX metadata_edition_fresh_decision ON public.metadata_edition_fresh(decision_id);

CREATE VIEW public.bound_metadata_pair AS
    SELECT r.release_id, r.id AS position_id, b.provider_id, b.provider_release_id, t.provider_track_id
    FROM public.release_track r
    JOIN public.provider_local_release b ON b.local_release_id=r.release_id
    JOIN public.provider_local_track t ON t.local_track_id=r.track_id AND t.provider_id=b.provider_id
        AND t.binding_release_id=b.provider_release_id;

-- Serialize absent edges as well as existing ones. A conflicting write also
-- invalidates a stale REPEATABLE READ snapshot without changing catalog xmin.
CREATE TABLE public.metadata_edition_fence (
    album uuid UNIQUE REFERENCES public.local_release(id) ON DELETE CASCADE,
    track uuid UNIQUE REFERENCES public.local_track(id) ON DELETE CASCADE,
    edition uuid UNIQUE REFERENCES public.provider_release(id) ON DELETE CASCADE,
    -- FIRST inserts and deletes this key in one transaction. Arbitration
    -- must not acquire an album FK lock before the binding CAS.
    first_album uuid UNIQUE,
    CHECK (num_nonnulls(album, track, edition, first_album)=1)
);

-- Refreshed under the edition fence from accepted decisions and their
-- live release and position owners. Multiple pins on one album agree.
CREATE TABLE public.metadata_edition_claim (
    edition uuid NOT NULL,
    album uuid NOT NULL,
    provider_id uuid NOT NULL,
    decision_id uuid NOT NULL,
    CONSTRAINT metadata_edition_owner PRIMARY KEY (edition),
    FOREIGN KEY (decision_id, album, provider_id, edition)
        REFERENCES public.metadata_edition(decision_id, release_id, provider_id, provider_release_id) ON DELETE CASCADE
);

-- A decision follows the outgoing CURRENT, independently of queue churn.
CREATE TABLE public.metadata_source_guard (
    position_id uuid PRIMARY KEY REFERENCES public.track_publication(position_id) ON DELETE CASCADE,
    output_epoch uuid NOT NULL,
    generation uuid NOT NULL,
    scope text NOT NULL CHECK (scope IN ('local_album_review', 'musicbrainz_metadata')),
    request_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    edition_id uuid NOT NULL,
    provider_track_id uuid NOT NULL,
    CHECK ('00000000-0000-0000-0000-000000000000'::uuid NOT IN (provider_id, edition_id, provider_track_id)),
    plan_digest text NOT NULL CHECK (plan_digest ~ '^[0-9a-f]{64}$'),
    lyrics jsonb NOT NULL CHECK (jsonb_typeof(lyrics)='object'
        AND COALESCE(lyrics->>'source','') IN ('none','lrclib')
        AND COALESCE(lyrics->>'input_digest','') ~ '^[0-9a-f]{64}$'),
    target_path text NOT NULL CHECK (target_path <> '')
);

CREATE TABLE public.metadata_source_receipt (
    request_id uuid PRIMARY KEY,
    release_id uuid NOT NULL,
    intent_digest text NOT NULL CHECK (intent_digest ~ '^[0-9a-f]{64}$'),
    token text NOT NULL CHECK (token ~ '^[0-9a-f]{64}$'),
    result jsonb NOT NULL CHECK (jsonb_typeof(result) = 'object')
);

-- Retain the answer across later edits, album deletion and output resets.
-- Replay survives removal of a release, source or registry card. Keep the
-- internal registry IDs separately from the public IDs (MBIDs for MusicBrainz).
CREATE TABLE public.recording_identity_receipt (
    request_id uuid PRIMARY KEY,
    intent_digest text NOT NULL CHECK (intent_digest ~ '^[0-9a-f]{64}$'),
    token text NOT NULL CHECK (token ~ '^[0-9a-f]{64}$'),
    release_id uuid NOT NULL,
    recording_id uuid NOT NULL,
    provider text NOT NULL CHECK (provider IN ('local', 'musicbrainz')),
    provider_id uuid NOT NULL,
    current_id uuid NOT NULL,
    target_id uuid NOT NULL CHECK (target_id <> current_id),
    old_provider_entity_id uuid NOT NULL,
    target_provider_entity_id uuid NOT NULL CHECK (target_provider_entity_id <> old_provider_entity_id),
    affected_releases integer NOT NULL CHECK (affected_releases > 0),
    affected_positions integer NOT NULL CHECK (affected_positions >= affected_releases)
);

CREATE INDEX recording_identity_retired ON public.recording_identity_receipt (provider_id, old_provider_entity_id);

-- Replay evidence only. No live catalog row or lookup is retained by this receipt.
CREATE TABLE public.catalog_match_refresh_receipt (
    operation_id uuid PRIMARY KEY REFERENCES public.operation_completion_receipt(operation_id) ON DELETE CASCADE,
    request_id uuid NOT NULL UNIQUE,
    release_id uuid NOT NULL,
    lookup_operation_id uuid NOT NULL,
    token_digest bytea NOT NULL CHECK (octet_length(token_digest) = 32),
    edition_id uuid NOT NULL,
    mbid uuid NOT NULL,
    authority text NOT NULL CHECK (authority IN ('standard', 'accepted')),
    owner_revision bigint NOT NULL,
    output_epoch uuid NOT NULL,
    provider_source_id uuid NOT NULL,
    provider_configuration_identity text NOT NULL,
    response_saved boolean NOT NULL,
    ack_generation bigint,
    ack_digest bytea,
    CHECK ((ack_generation IS NULL AND ack_digest IS NULL) OR
        (response_saved AND ack_generation IS NOT NULL AND ack_generation > 0
         AND ack_digest IS NOT NULL AND octet_length(ack_digest) = 32))
);

CREATE TABLE public.catalog_match_receipt (
    request_id uuid PRIMARY KEY,
    release_id uuid NOT NULL,
    intent_digest text NOT NULL CHECK (intent_digest ~ '^[0-9a-f]{64}$'),
    token text NOT NULL CHECK (token ~ '^[0-9a-f]{64}$'),
    changed integer NOT NULL CHECK (changed >= 0),
    new_manual integer NOT NULL CHECK (new_manual >= 0)
);

CREATE TABLE public.catalog_priority_receipt (
    request_id uuid PRIMARY KEY,
    token text NOT NULL CHECK (token ~ '^[0-9a-f]{64}$'),
    applied integer NOT NULL CHECK (applied > 0)
);

INSERT INTO public.provider (id, code) VALUES ('00000000-0000-4000-8000-000000000001', 'local');

-- One replay marker per inventory. It survives operation history cleanup.
CREATE TABLE public.source_scan_apply_receipt (
    source_root_id uuid PRIMARY KEY REFERENCES public.source_root(id) ON DELETE CASCADE,
    scan_generation bigint NOT NULL,
    operation_id uuid NOT NULL
);

-- Resolve the execution fence only for the exact saved file version.
CREATE VIEW public.incoming_group_location_execution AS
SELECT member.*, COALESCE((
    SELECT w.id FROM public.source_analysis_work w
    WHERE w.current_location_id=member.location_id AND w.source_root_id=member.source_root_id
      AND w.configured_path=member.configured_path AND w.inventory_path=member.inventory_path
      AND w.relative_path=member.relative_path AND w.size_bytes=member.size_bytes AND w.mtime=member.mtime
      AND w.invalidated_at IS NULL
), member.location_id) AS work_id
FROM public.incoming_group_member_location member;

-- A location retains its media association across replacement of analysis work.
-- Never project it onto a saved member from a different inventory or file version.
CREATE VIEW public.incoming_group_member_media AS
SELECT m.group_id, m.variant_id, m.location_id, l.media_variant_id
FROM public.incoming_group_member_location m
JOIN public.source_location l ON l.id=m.location_id AND l.source_root_id=m.source_root_id
    AND l.relative_path=m.relative_path AND l.size_bytes=m.size_bytes AND l.mtime=m.mtime
JOIN public.source_root r ON r.id=m.source_root_id
    AND r.configured_path=m.configured_path AND r.inventory_path=m.inventory_path
WHERE l.media_variant_id IS NOT NULL;

CREATE INDEX matching_provider_dependency_request_idx ON public.matching_provider_dependency(request_id);
CREATE INDEX matching_apply_request_parent_idx ON public.matching_apply_request(parent_run_id);

-- The owner is a delivery, not a lease on a path. Its live steps determine
-- whether another verified copy must wait.
CREATE TABLE public.media_variant_analysis (
    source_sha256 bytea PRIMARY KEY REFERENCES public.media_variant(source_sha256) ON DELETE CASCADE,
    owner_work_id uuid NOT NULL REFERENCES public.source_analysis_work(id) ON DELETE CASCADE,
    operation_id uuid NOT NULL,
    operation_attempt integer NOT NULL CHECK (operation_attempt > 0),
    job_id bigint NOT NULL CHECK (job_id > 0)
);
CREATE INDEX media_variant_analysis_owner_idx ON public.media_variant_analysis(owner_work_id);

-- Private per-request checkpoint. River is installed separately. A job ID
-- identifies the reserving execution, never the owner of the whole walk.
CREATE TABLE public.provider_musicbrainz_delivery (
    obligation text NOT NULL CHECK (obligation ~ '^[0-9a-f]{64}$'),
    fingerprint text NOT NULL CHECK (fingerprint ~ '^[0-9a-f]{64}$'),
    job_id bigint NOT NULL CHECK (job_id > 0),
    river_attempt integer NOT NULL CHECK (river_attempt > 0),
    attempted_at timestamptz NOT NULL,
    attempts integer NOT NULL CHECK (attempts BETWEEN 0 AND 3),
    state text NOT NULL CHECK (state IN ('pending','reserved','complete','failed')),
    reason text NOT NULL CHECK (reason IN ('reserved','continuation','cooldown','ok','replacement',
        'invalid_artist_browse','not_found','empty_response','invalid_response','http_status',
        'network_failure','http_deadline','cancelled','admission_deadline')),
    status integer NOT NULL DEFAULT 0 CHECK (status BETWEEN 0 AND 599),
    retry_after timestamptz,
    scheduled_at timestamptz,
    unavailable boolean NOT NULL DEFAULT false,
    replacement uuid,
    authority jsonb,
    fetched_at timestamptz,
    payload bytea,
    PRIMARY KEY (obligation, fingerprint),
    CHECK ((state = 'pending') = (scheduled_at IS NOT NULL)),
    CHECK (state = 'pending' OR attempts > 0),
    CHECK ((state = 'complete') = (reason = 'ok')),
    CHECK ((state = 'complete') = (payload IS NOT NULL)),
    CHECK (payload IS NULL OR (octet_length(payload) BETWEEN 1 AND 8388608 AND status BETWEEN 200 AND 299)),
    CHECK ((reason = 'replacement') = (replacement IS NOT NULL))
);
CREATE UNIQUE INDEX provider_musicbrainz_delivery_reserved_idx
    ON public.provider_musicbrainz_delivery (obligation) WHERE state='reserved';

CREATE UNIQUE INDEX provider_musicbrainz_delivery_execution_idx
    ON public.provider_musicbrainz_delivery (job_id,river_attempt,attempted_at) WHERE state<>'pending';

CREATE TABLE public.provider_recording_ttl_browse (
    provider_source_id uuid NOT NULL REFERENCES public.provider_source(id) ON DELETE CASCADE,
    configuration_identity text NOT NULL,
    recording_mbid uuid NOT NULL,
    release_mbid uuid NOT NULL,
    obligation text NOT NULL,
    root_job_id bigint NOT NULL,
    PRIMARY KEY (provider_source_id, configuration_identity, recording_mbid, release_mbid)
);
