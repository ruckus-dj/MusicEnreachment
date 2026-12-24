import { useState } from "react";
import { meloTrovePaths } from "../../../ui/app/MeloTroveRoute";
import { catalogueMessage } from "../../../ui/features/library/catalogueMessages";
import type { LibraryReleaseOverviewModel } from "../../../ui/features/library/LibraryReleaseWorkspaceView";
import {
  libraryArtistAddressHref,
  libraryPositionHref,
} from "../../../ui/features/library/libraryDetailRoute";
import type { MetadataSourceModel } from "../../../ui/features/library/MetadataSource";
import type {
  ReleaseOverviewCredit,
  ReleaseOverviewMedia,
} from "../../../ui/features/library/ReleaseOverviewView";
import type { Locale } from "../../../ui/i18n/types";
import { useI18n } from "../demoPreferences";
import {
  type ReleasePublicationDemoProvider,
  useReleasePublicationDemoModel,
} from "../publication/ReleasePublicationDemo";
import {
  type ReleasePublicationPreviewState,
  useReleasePublicationPreviewState,
} from "../publication/useReleasePublicationPreviewState";
import { albumCoverSample } from "./albumCoverSamples";
import { availabilityRowClass } from "./availabilityRows";
import {
  type CatalogArtist,
  metadataChanged,
  type OriginalRelease,
  type OriginalTrack,
  type SourceFiles,
  trackNumberFacts,
} from "./catalogData";
import {
  type DeletionOperation,
  deletionRequestSource,
} from "./DeletionRequest";
import {
  libraryPositionSourceFacts,
  sourceVariantIds,
} from "./libraryPositionSourceFacts";
import { demoPrimaryArtist } from "./libraryPrimaryArtistDemo";
import { useDemoReleaseMetadataEditorModel } from "./metadata/ReleaseMetadataEditor";
import { releaseCreditValues } from "./metadata/scopedArtistCredits";
import { releaseMusicBrainzHref } from "./musicBrainzLinks";
import {
  type DemoReleaseCoverEditorModel,
  type DemoReleaseCoverState,
  useReleaseCoverEditorDemoModel,
} from "./useReleaseCoverEditorDemoModel";

export type ReleaseOverviewScreenProps = {
  metadataSource?: MetadataSourceModel;
  release: OriginalRelease;
  artists: CatalogArtist[];
  files: SourceFiles;
  /** Current release selection supplied by the portable workspace. */
  selected?: ReadonlySet<string>;
  onSelect?: (ids: readonly string[], value: boolean) => void;
  onUpdateRelease?: (release: OriginalRelease) => void;
  onQueueDeletion?: (operation: DeletionOperation) => void;
  primaryArtistResolution?: {
    ready: boolean;
    backHref: string;
    trackHref: string;
  };
  publication?: ReleasePublicationDemoProvider;
  genresLoaded?: boolean;
  onLoadGenres?: () => void | Promise<void>;
  /** Host-resolved source availability, excluding stale inventory. */
  availableSourceIds?: ReadonlySet<string>;
  /** Saved demo cover Files keyed by the host; omitted for local state. */
  coverState?: DemoReleaseCoverState;
  /** Records a locally saved cover state without touching release data. */
  onCoverStateChange?: (state: DemoReleaseCoverState) => void;
  musicBrainzBaseURL?: string;
};

/** Resolved facts and narrow actors for one release overview projection. */
type ReleaseOverviewDemoModelInput = {
  metadataSource?: MetadataSourceModel;
  primaryArtistResolution?: ReleaseOverviewScreenProps["primaryArtistResolution"];
  locale: Locale;
  release: OriginalRelease;
  artists: CatalogArtist[];
  files: SourceFiles;
  selected: ReadonlySet<string>;
  onSelect?: (ids: readonly string[], value: boolean) => void;
  onQueueDeletion?: (operation: DeletionOperation) => void;
  publication?: ReleasePublicationDemoProvider;
  genresLoaded: boolean;
  onLoadGenres?: () => void | Promise<void>;
  /** Host-resolved source availability, excluding stale inventory. */
  availableSourceIds?: ReadonlySet<string>;
  saveRelease: (release: OriginalRelease) => void;
  /** Uncontrolled local release: the demo owns the saved record. */
  local: boolean;
  /** Resolved MusicBrainz base URL used for the compact provider link. */
  musicBrainzBaseURL: string;
  /** Browser-only cover controller and its selected preview. */
  coverEditor?: DemoReleaseCoverEditorModel;
  /** Host-owned aggregate preview state kept across dialog mounts. */
  publicationPreview?: ReleasePublicationPreviewState;
};

/**
 * Project one release into the retained overview model. This stays free of
 * React state so the host can reuse the same overview composition while a
 * position route owns the workspace selection.
 */
function buildReleaseOverviewDemoModel({
  metadataSource,
  primaryArtistResolution,
  locale,
  release,
  artists,
  files,
  selected,
  onSelect,
  onQueueDeletion,
  publication,
  genresLoaded,
  onLoadGenres,
  availableSourceIds,
  saveRelease,
  local,
  musicBrainzBaseURL,
  coverEditor,
  publicationPreview,
}: ReleaseOverviewDemoModelInput): LibraryReleaseOverviewModel {
  const m = (
    key: Parameters<typeof catalogueMessage>[1],
    values?: Record<string, string | number>,
  ) => catalogueMessage(locale, key, values);
  const artist = artists.find((item) => item.id === release.artistId);
  const hasAudio = (track: OriginalTrack) =>
    Boolean(track.published) ||
    sourceVariantIds(track).some(
      (id) => files[id]?.available && files[id]?.locations?.length,
    );
  const trackRows = release.tracks.map((track) => ({
    id: track.id,
    positionNumber: trackNumberFacts(release, track),
    title: track.title,
    href: libraryPositionHref(release.id, track.id),
    durationMs: track.duration == null ? null : track.duration * 1000,
    ...libraryPositionSourceFacts(track, files, availableSourceIds),
    publication: track.published
      ? {
          state: "published" as const,
          container: track.published.container,
          codec: track.published.codec,
        }
      : { state: "not-published" as const },
    isNewRecording: !track.recordingId,
    fileEvidence: track.observedFile ?? undefined,
    metadataChanged: track.published
      ? metadataChanged(release, track, artists)
      : false,
    filterClass: availabilityRowClass(track, "all", hasAudio),
    selection: onSelect
      ? {
          isSelected: selected.has(track.id),
          onChange: (value: boolean) => onSelect([track.id], value),
        }
      : undefined,
  }));
  const trackIds = release.tracks.map((track) => track.id);
  const everySelected = release.tracks.every((track) => selected.has(track.id));
  const someSelected = release.tracks.some((track) => selected.has(track.id));
  const creditFor = (
    artistId: string | null | undefined,
    fallbackName?: string | null,
  ): ReleaseOverviewCredit | null => {
    const resolved = artistId
      ? artists.find((item) => item.id === artistId)
      : undefined;
    const name = fallbackName || resolved?.name;
    if (!name) return null;
    return {
      name,
      ...(resolved ? { href: libraryArtistAddressHref(resolved.id) } : {}),
      joinPhrase: null,
    };
  };
  const explicitCredits = (release.credits ?? []).flatMap(
    (credit, index, all) => {
      const entry = creditFor(
        credit.artistId,
        credit.credit || credit.name || null,
      );
      return entry
        ? [
            {
              ...entry,
              joinPhrase:
                credit.joinPhrase ?? (index < all.length - 1 ? ", " : ""),
              role: credit.role ?? null,
            },
          ]
        : [];
    },
  );
  const fallbackCredit = creditFor(release.artistId);
  const credentials: ReleaseOverviewCredit[] = explicitCredits.length
    ? explicitCredits
    : fallbackCredit
      ? [fallbackCredit]
      : [];
  const mediaRecords = release.media ?? [];
  const singleKnownMedium = mediaRecords.length === 1;
  const media: ReleaseOverviewMedia[] = mediaRecords.map((medium, index) => {
    const number = index + 1;
    return {
      key: `${release.id}:medium:${number}`,
      number,
      title: medium.title,
      format: medium.format,
      tracks: trackRows.filter((track) => {
        const source = release.tracks.find((item) => item.id === track.id);
        if (source?.medium != null) return source.medium === number;
        // Local provider records a known single format without per-track
        // medium values; keep that known membership at projection.
        return singleKnownMedium && number === 1;
      }),
    };
  });
  const assignedTrackIds = new Set(
    media.flatMap((medium) => medium.tracks.map((track) => track.id)),
  );
  const fallbackTracks = media.length ? undefined : trackRows;
  const unassignedTracks = media.length
    ? trackRows.filter((track) => !assignedTrackIds.has(track.id))
    : undefined;
  const durationTotal =
    release.tracks.length > 0 &&
    release.tracks.every((track) => Number.isFinite(track.duration))
      ? release.tracks.reduce((sum, track) => sum + (track.duration ?? 0), 0)
      : null;
  const ariaLabel = `${release.title} · ${release.year} · ${release.catalog || "—"}`;
  const providerHref = releaseMusicBrainzHref(musicBrainzBaseURL, release);
  const primary = demoPrimaryArtist(
    releaseCreditValues(release, artists),
    artists,
    release.primaryArtistId,
    (id) => saveRelease({ ...release, primaryArtistId: id }),
  );

  return {
    metadataSource,
    libraryHref: meloTrovePaths.library,
    artistHref: primary.effectiveId
      ? libraryArtistAddressHref(primary.effectiveId)
      : undefined,
    heading: {
      title: release.title,
      disambiguation: release.disambiguation,
      year: release.year,
      country: release.country,
      label: release.label,
      catalog: release.catalog,
      providerHref,
      providerText:
        release.provider === "Local"
          ? "Local"
          : release.providerId
            ? release.provider || "MusicBrainz"
            : m("localRelease"),
      palette: release.color || artist?.color,
      artwork:
        coverEditor?.selectedImageSrc || coverEditor?.selectedImageFile
          ? {
              imageSrc: coverEditor.selectedImageSrc,
              imageFile: coverEditor.selectedImageFile,
              imageAlt: coverEditor.selectedImageAlt,
            }
          : { imageSrc: albumCoverSample(release.id) },
      counts: {
        positions: release.tracks.length,
        published: release.tracks.filter((track) => track.published).length,
      },
      durationSeconds: durationTotal,
      selection: onSelect
        ? {
            isSelected: release.tracks.length > 0 && everySelected,
            isIndeterminate: someSelected && !everySelected,
            isDisabled: !release.tracks.length,
            onChange: (value) => onSelect(trackIds, value),
          }
        : undefined,
    },
    credentials,
    primaryArtist: primary.control,
    primaryArtistResolution,
    media,
    fallbackTracks,
    unassignedTracks,
    metadataEditor: {
      key: release.id,
      useModel(editing) {
        return useDemoReleaseMetadataEditorModel(
          {
            release,
            artists,
            genresLoaded,
            onLoadGenres,
            local,
            onSave: saveRelease,
          },
          editing,
        );
      },
    },
    publication: publication
      ? {
          key: `publication-${release.id}`,
          useModel: function usePublicationModel() {
            return useReleasePublicationDemoModel({
              release,
              provider: publication,
              selectedIds: selected,
              preview: publicationPreview,
            });
          },
        }
      : undefined,
    deletion: onQueueDeletion
      ? deletionRequestSource({
          locale,
          iconOnly: true,
          triggerLabel: `${m("deleteAlbum")} ${ariaLabel}`,
          release,
          onQueue: onQueueDeletion,
        })
      : undefined,
    // The demo cover editor binds only browser File state.
    cover: coverEditor?.source,
  };
}

const emptySelection: ReadonlySet<string> = new Set();

/** Provides facts and actions for the requested edition. */
export function useReleaseOverviewDemoModel({
  metadataSource,
  release: givenRelease,
  artists,
  files,
  selected = emptySelection,
  onSelect,
  onUpdateRelease,
  onQueueDeletion,
  publication,
  genresLoaded = false,
  onLoadGenres,
  availableSourceIds,
  coverState,
  onCoverStateChange,
  primaryArtistResolution,
  musicBrainzBaseURL,
}: ReleaseOverviewScreenProps): LibraryReleaseOverviewModel {
  const { locale } = useI18n();
  const [localRelease, setLocalRelease] = useState(givenRelease);
  if (localRelease.id !== givenRelease.id) setLocalRelease(givenRelease);
  const release = onUpdateRelease ? givenRelease : localRelease;
  const publicationPreview = useReleasePublicationPreviewState(release.id);
  const coverEditor = useReleaseCoverEditorDemoModel({
    releaseId: release.id,
    state: coverState,
    onChange: onCoverStateChange,
  });
  const saveRelease = (updated: OriginalRelease) => {
    if (onUpdateRelease) onUpdateRelease(updated);
    else setLocalRelease(updated);
  };

  return buildReleaseOverviewDemoModel({
    metadataSource,
    locale,
    release,
    artists,
    files,
    selected,
    onSelect,
    onQueueDeletion,
    publication,
    genresLoaded,
    onLoadGenres,
    availableSourceIds,
    saveRelease,
    local: !onUpdateRelease,
    musicBrainzBaseURL: musicBrainzBaseURL ?? "",
    coverEditor,
    publicationPreview,
    primaryArtistResolution,
  });
}
