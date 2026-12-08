import type {
  LibraryReleaseSelection,
  LibraryReleaseWorkspaceViewProps,
} from "../../../ui/features/library/LibraryReleaseWorkspaceView";
import type { TrackProviderRefreshModel } from "../../../ui/features/library/TrackScreenView";
import { useI18n } from "../demoPreferences";
import type { DemoPositionPublicationSource } from "../publication/ContextPublicationPreview";
import {
  demoMusicBrainzEntityId,
  musicBrainzEntityHref,
} from "./musicBrainzLinks";
import {
  type ReleaseOverviewScreenProps,
  useReleaseOverviewDemoModel,
} from "./useReleaseOverviewDemoModel";
import {
  type TrackScreenProps,
  useTrackScreenDemoProvider,
} from "./useTrackScreenDemoProvider";

type DemoLibraryReleaseWorkspaceModelProps = {
  /** Release facts, selection and actors for the retained overview. */
  overview: ReleaseOverviewScreenProps;
  /** Active position actors; `null` (or omitted) selects the edition. */
  position?: TrackScreenProps | null;
  contextualPublications?: ReadonlyMap<string, DemoPositionPublicationSource>;
  providerRefresh?: TrackProviderRefreshModel;
  musicBrainzBaseURL: string;
  selection: LibraryReleaseSelection;
};

export function useDemoLibraryReleaseWorkspaceModel({
  overview,
  position = null,
  contextualPublications,
  providerRefresh,
  musicBrainzBaseURL,
  selection,
}: DemoLibraryReleaseWorkspaceModelProps): LibraryReleaseWorkspaceViewProps {
  const { locale } = useI18n();
  const positionKey = position?.track.id;
  const overviewModel = useReleaseOverviewDemoModel({
    ...overview,
    ...selection,
    musicBrainzBaseURL,
  });
  const recordingHrefs = new Map(
    overview.release.tracks.map((track) => [
      track.id,
      musicBrainzEntityHref(
        musicBrainzBaseURL,
        "recording",
        demoMusicBrainzEntityId("recording", track.recordingId),
      ),
    ]),
  );
  const withProviderLinks = <Row extends { id: string }>(
    rows: readonly Row[] | undefined,
  ) =>
    rows?.map((row) => ({
      ...row,
      providerHref: recordingHrefs.get(row.id),
    }));
  const linkedOverview =
    "media" in overviewModel
      ? {
          ...overviewModel,
          media: overviewModel.media.map((medium) => ({
            ...medium,
            tracks: withProviderLinks(medium.tracks) ?? medium.tracks,
          })),
          fallbackTracks: withProviderLinks(overviewModel.fallbackTracks),
          unassignedTracks: withProviderLinks(overviewModel.unassignedTracks),
        }
      : overviewModel;
  const positionModel = useTrackScreenDemoProvider(
    position,
    musicBrainzBaseURL,
  );
  return {
    locale,
    overview: linkedOverview,
    overviewProviderRefresh: providerRefresh,
    positions: overview.release.tracks.map(({ id }) => ({
      id,
      screen: {
        ...(id === positionKey ? { ...positionModel, providerRefresh } : {}),
        contextualPublication:
          contextualPublications?.get(id) ??
          (id === positionKey
            ? positionModel?.contextualPublication
            : undefined),
      },
    })),
  };
}
