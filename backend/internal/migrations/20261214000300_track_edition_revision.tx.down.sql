DROP TRIGGER advance_release_track_edition_revisions_on_update ON public.release_track;
DROP TRIGGER advance_release_track_edition_revisions ON public.release_track;
DROP FUNCTION public.advance_release_track_edition_revisions();
DROP FUNCTION public.advance_track_edition_revision(uuid, bigint);
DROP TRIGGER provision_track_edition_revision ON public.local_track;
DROP FUNCTION public.provision_track_edition_revision();
DROP TABLE public.track_edition_revision;
