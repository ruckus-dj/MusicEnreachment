import { meloTrovePaths } from "../../../ui/app/MeloTroveRoute";
import type { LibraryReleasePositionModel } from "../../../ui/features/library/LibraryReleaseWorkspaceView";
import type { TrackScreenPublicationIssueView } from "../../../ui/features/library/TrackScreenView";
import { useI18n } from "../demoPreferences";
import type { DemoPositionPublicationSource } from "../publication/ContextPublicationPreview";
import { publicationMetadataDiff } from "../publication/publicationMetadataDiff";
import { releaseHref } from "./artistReleaseRoute";
import {
  type CatalogArtist,
  catalogData,
  effectiveRecordingTitle,
  type OriginalRelease,
  type OriginalTrack,
  originalArtistName,
  originalFiles,
  originalProviders,
  recordingIdentity,
  type SourceFiles,
  trackNumberLabel,
} from "./catalogData";
import {
  type DeletionOperation,
  deletionRequestSource,
} from "./DeletionRequest";
import { demoPrimaryArtist } from "./libraryPrimaryArtistDemo";
import { useRecordingGenreEditorDemoProvider } from "./metadata/RecordingGenreEditor";
import { positionCreditValues } from "./metadata/scopedArtistCredits";
import { useDemoTrackMetadataEditorsModel } from "./metadata/TrackMetadataEditors";
import {
  demoMusicBrainzEntityId,
  musicBrainzEntityHref,
} from "./musicBrainzLinks";
import { tagsComparisonModel } from "./TagsComparison";
import { formatTrackMessage, trackMessage } from "./trackMessages";

export type TrackScreenProps = {
  release: OriginalRelease;
  track: OriginalTrack;
  onPreview?: () => void;
  publicationPreviewNotice?: string;
  publicationIssue?: TrackScreenPublicationIssueView;
  queueBackHref?: string;
  contextualPublication?: DemoPositionPublicationSource;
  onMutate?: (update: (current: OriginalTrack) => OriginalTrack) => void;
  onRecordingChange?: (
    update: (current: OriginalTrack) => OriginalTrack,
  ) => void;
  genresLoaded?: boolean;
  onLoadGenres?: () => void | Promise<void>;
  onQueueDeletion?: (operation: DeletionOperation) => void;
  files?: SourceFiles;
  artists?: CatalogArtist[];
  providers?: OriginalRelease[];
};

const duration = (seconds: number) =>
  `${Math.floor(seconds / 60)}:${String(Math.round(seconds % 60)).padStart(2, "0")}`;

/**
 * Maps the active position's fixtures and domain actors to the portable view.
 * The view decides which source, if any, to inspect.
 */
export function useTrackScreenDemoProvider(
  props?: TrackScreenProps | null,
  musicBrainzBaseURL?: string,
): LibraryReleasePositionModel | null {
  const { locale } = useI18n();
  if (!props) return null;
  const {
    release,
    track,
    onPreview,
    publicationPreviewNotice,
    publicationIssue,
    queueBackHref,
    contextualPublication,
    onMutate,
    onRecordingChange,
    genresLoaded = true,
    onLoadGenres,
    onQueueDeletion,
    files = originalFiles,
    artists,
    providers,
  } = props;
  const sourceIds = track.sourceIds ?? (track.sourceId ? [track.sourceId] : []);
  const recordingId = recordingIdentity(track);
  const localArtists = artists ?? catalogData.artists;
  const positionCredits = positionCreditValues(track, localArtists);
  const creditedArtists = positionCredits
    .map((credit, index) => {
      const name =
        credit.creditName || originalArtistName(credit.artistId, localArtists);
      return index === positionCredits.length - 1
        ? name
        : `${name}${credit.joinPhrase ?? ", "}`;
    })
    .join("")
    .trim();
  const genres =
    track.recordingMetadata?.genre ??
    (track.recordingGenreRefs?.length
      ? track.recordingGenreRefs.map((genre) => genre.name)
      : track.recordingGenres);
  const genreNames = (genres ?? []).filter(Boolean).join(", ");
  const primaryArtist = onMutate
    ? demoPrimaryArtist(
        positionCredits,
        localArtists,
        track.primaryArtistId,
        (id) => onMutate((current) => ({ ...current, primaryArtistId: id })),
      ).control
    : undefined;
  const file = track.sourceId ? files[track.sourceId] : undefined;
  const providerRelease = originalProviders.find((item) =>
    item.tracks.some((candidate) => candidate.id === track.providerTrackId),
  );
  const providerTrack = providerRelease?.tracks.find(
    (candidate) => candidate.id === track.providerTrackId,
  );
  const changes = publicationMetadataDiff(release, track, artists);
  const changed = changes.length > 0;
  const outputStatus = !track.published
    ? null
    : track.observedFile?.state === "changed" ||
        track.observedFile?.state === "drift"
      ? trackMessage(locale, "fileChanged")
      : track.observedFile?.state === "missing" &&
          track.observedFile.rootAvailable === true
        ? trackMessage(locale, "fileMissing")
        : track.observedFile?.state === "missing" ||
            track.observedFile?.state === "output-unavailable"
          ? trackMessage(locale, "publicationRootUnavailable")
          : track.observedFile?.state === "available" ||
              track.observedFile?.state === "unchanged"
            ? trackMessage(locale, "noDeviations")
            : trackMessage(locale, "fileStateNotChecked");
  const metadataStatus = track.published
    ? changed
      ? formatTrackMessage(locale, "metadataChanged", {
          count: changes.reduce(
            (count, group) => count + group.changes.length,
            0,
          ),
        })
      : trackMessage(locale, "metadataMatches")
    : undefined;
  const sourceItems = sourceIds.flatMap((id) => {
    const source = files[id];
    if (!source) return [];
    const availability = trackMessage(
      locale,
      source.available ? "available" : "unavailable",
    );
    return [
      {
        id,
        label: source.name,
        summary: `${source.codec} · ${duration(source.duration)} · ${availability}`,
        selected: track.sourceId === id,
        tags: source.tags,
      },
    ];
  });
  return {
    publicationIssue,
    queueBackHref,
    metadataFacts: [
      {
        id: "artists",
        label: locale === "ru" ? "Исполнители" : "Artists",
        value: creditedArtists || "—",
      },
      {
        id: "genres",
        label: locale === "ru" ? "Жанры" : "Genres",
        value: genreNames || "—",
      },
    ],
    heading: {
      displayNumber: track.displayedNumber?.trim()
        ? track.displayedNumber
        : String(track.position).padStart(2, "0"),
      title: track.title,
      artist: originalArtistName(track.artistId, artists),
      releaseTitle: release.title,
      releaseHref: releaseHref(release.id),
      libraryHref: meloTrovePaths.library,
      providerHref: musicBrainzEntityHref(
        musicBrainzBaseURL ?? "",
        "recording",
        demoMusicBrainzEntityId("recording", track.recordingId),
      ),
    },
    editors:
      onMutate || onRecordingChange
        ? {
            primaryArtist,
            positionNumber: trackNumberLabel(release, track),
            genre:
              recordingId && onRecordingChange
                ? {
                    key: recordingId,
                    useModel(context) {
                      return useRecordingGenreEditorDemoProvider(
                        {
                          track,
                          genresLoaded,
                          onLoadGenres,
                          onRecordingChange,
                        },
                        context,
                      );
                    },
                  }
                : undefined,
            metadata: {
              key: track.id,
              useModel() {
                return useDemoTrackMetadataEditorsModel({
                  track,
                  artists: artists ?? catalogData.artists,
                  onMutate: onMutate ?? (() => undefined),
                  onRecordingChange,
                });
              },
            },
          }
        : undefined,
    sources: {
      position: trackNumberLabel(release, track),
      items: sourceItems,
      tagInspection: {
        key: `${release.id}:${track.id}`,
        useModel(fileId) {
          return {
            comparison: {
              key: fileId,
              useModel(locationId) {
                return tagsComparisonModel(
                  {
                    artists,
                    release,
                    track,
                    files,
                    providers,
                    fileId,
                  },
                  locationId,
                );
              },
            },
          };
        },
      },
    },
    publication: {
      published: Boolean(track.published),
      status: metadataStatus,
      output: track.published
        ? {
            label:
              track.published.path.split(/[/\\]/).at(-1) ||
              track.published.path,
            summary: [track.published.codec, track.published.container]
              .filter(Boolean)
              .join(" · "),
          }
        : undefined,
      metadataChanges: track.published ? changes : undefined,
      outputStatus: outputStatus ?? undefined,
      onPreview,
      previewNotice: publicationPreviewNotice,
    },
    contextualPublication,
    deletion:
      track.published && onQueueDeletion
        ? deletionRequestSource({
            locale,
            release,
            track,
            onQueue: onQueueDeletion,
          })
        : undefined,
    technical: {
      position: trackNumberLabel(release, track),
      title: track.title,
      durationMs:
        track.duration == null ? null : Math.round(track.duration * 1000),
      recordingTitle: track.recordingScalarIntent?.title
        ? effectiveRecordingTitle(track)
        : track.recordingTitle ||
          providerTrack?.title ||
          trackMessage(
            locale,
            track.recordingId ? "linkedRecording" : "unlinkedRecording",
          ),
      fileState:
        outputStatus ??
        (track.observedFile
          ? trackMessage(locale, "fileChangedOutside")
          : trackMessage(locale, "noFileChangesMarked")),
      sourceFormat: file
        ? `${file.codec} · ${duration(file.duration)}`
        : undefined,
      path: file?.path,
      composition: track.recordingId ?? undefined,
      providerHint:
        track.providerTitle ||
        providerTrack?.title ||
        trackMessage(locale, "noProviderHint"),
      externalChangeTime: track.observedFile?.mtime,
      help: trackMessage(locale, "localChangesHelp"),
      current: track.published
        ? {
            details: {
              container: track.published.container,
              codec: track.published.codec,
              path: track.published.path,
              observed: {
                kind: "snapshot",
                value: track.published.readAt,
              },
            },
            tags: track.published.tags,
          }
        : undefined,
    },
  };
}
