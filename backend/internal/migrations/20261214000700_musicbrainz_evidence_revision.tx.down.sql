DROP TRIGGER advance_musicbrainz_evidence_revisions ON public.musicbrainz_lookup_issue;
DROP TRIGGER advance_musicbrainz_evidence_revisions ON public.provider_response_cache;
DROP TRIGGER advance_musicbrainz_evidence_revisions ON public.provider_source_entity;

DROP FUNCTION public.advance_musicbrainz_evidence_revisions();
DROP FUNCTION public.is_musicbrainz_evidence_provider(uuid);
DROP FUNCTION public.advance_musicbrainz_evidence_revision(uuid, text, text, bigint);
DROP TABLE public.musicbrainz_evidence_revision;
