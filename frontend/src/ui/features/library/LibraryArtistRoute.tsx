import { useEffect } from "react";
import { navigateHash } from "../../app/hashLocation";
import type { LibraryPageModel } from "../../app/MeloTroveProvider";
import {
  ArtistScreenView,
  buildLibraryArtistScreenViewProps,
  type LibraryArtistPageData,
} from "./ArtistScreenView";
import { LibrarySelectionScreenFrame } from "./LibrarySelectionScreenFrame";
import {
  LibrarySelectionControlContext,
  useLibrarySelectionScreen,
} from "./LibrarySelectionWorkspace";
import { parseLibraryArtistAddress } from "./libraryDetailRoute";
import { libraryListRouteHref } from "./libraryListRoute";
import {
  type LibraryArtistRequest,
  useLibraryArtistRouteState,
} from "./useLibraryArtistRouteState";

export type LibraryArtistReader = (
  request: LibraryArtistRequest,
) => LibraryPageModel<LibraryArtistPageData>;

export function LibraryArtistRoute({
  artistId,
  useModel,
}: {
  artistId: string;
  useModel: LibraryArtistReader;
}) {
  const route = useLibraryArtistRouteState(artistId);
  const { page, selection: membership } = useModel(route.request);
  useEffect(() => {
    if (page.outcome !== "artist-deleted") return;
    const activeArtist = parseLibraryArtistAddress(window.location.hash);
    if (activeArtist?.artistId === artistId)
      navigateHash(libraryListRouteHref(activeArtist));
  }, [artistId, page.outcome]);
  const selection = useLibrarySelectionScreen(
    membership,
    page.locale,
    route.pageHref(route.request.offset),
    false,
  );
  const props = buildLibraryArtistScreenViewProps(page, route);
  const artistControl = selection?.control({ kind: "artist", id: artistId });
  const screen = (
    <ArtistScreenView
      {...(props.heading && artistControl
        ? {
            ...props,
            heading: {
              ...props.heading,
              selection: {
                total: artistControl.total,
                selected: artistControl.selected,
                onChange: artistControl.isDisabled
                  ? undefined
                  : artistControl.onChange,
              },
            },
          }
        : props)}
    />
  );
  return selection ? (
    <LibrarySelectionControlContext.Provider value={selection.control}>
      <LibrarySelectionScreenFrame {...selection.frame}>
        {screen}
      </LibrarySelectionScreenFrame>
    </LibrarySelectionControlContext.Provider>
  ) : (
    screen
  );
}
