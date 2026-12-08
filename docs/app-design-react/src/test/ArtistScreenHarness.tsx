import { useDemoLibraryArtistModel } from "../demo/providers/library/ArtistScreen";
import {
  ArtistScreenView,
  buildLibraryArtistScreenViewProps,
} from "../ui/features/library/ArtistScreenView";
import { useLibraryArtistRouteState } from "../ui/features/library/useLibraryArtistRouteState";

type Props = Omit<
  Parameters<typeof useDemoLibraryArtistModel>[1],
  "musicBrainzBaseURL"
> & { artistId: string };

export function ArtistScreenHarness({ artistId, ...props }: Props) {
  const routeState = useLibraryArtistRouteState(artistId);
  const page = useDemoLibraryArtistModel(routeState.request, {
    ...props,
    musicBrainzBaseURL: "",
  });
  return (
    <ArtistScreenView
      {...buildLibraryArtistScreenViewProps(page, routeState)}
    />
  );
}
