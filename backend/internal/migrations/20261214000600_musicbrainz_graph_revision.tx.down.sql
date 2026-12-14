DROP TRIGGER advance_musicbrainz_graph_revisions ON public.musicbrainz_manual_release_receipt;
DROP TRIGGER advance_musicbrainz_graph_revisions ON public.musicbrainz_manual_entity_receipt;
DROP TRIGGER advance_musicbrainz_graph_revisions ON public.musicbrainz_accepted_alias;
DROP TRIGGER advance_musicbrainz_graph_revisions ON public.provider_local_artist;
DROP TRIGGER advance_musicbrainz_graph_revisions ON public.provider_recording;
DROP TRIGGER advance_musicbrainz_graph_revisions ON public.provider_release;
DROP TRIGGER advance_musicbrainz_graph_revisions ON public.provider_artist;

DROP FUNCTION public.advance_musicbrainz_graph_revisions();
DROP FUNCTION public.musicbrainz_graph_registry_key(uuid, text, uuid);
DROP FUNCTION public.advance_musicbrainz_graph_revision(uuid, text, text, bigint);
DROP TABLE public.musicbrainz_graph_revision;
