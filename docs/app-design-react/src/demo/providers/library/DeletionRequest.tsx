import {
  type CatalogueMessage,
  catalogueMessage,
} from "../../../ui/features/library/catalogueMessages";
import type { LibraryPreparedDeletionSource } from "../../../ui/features/library/LibraryDeletionControlOutlet";
import {
  type LibraryDeletionCoartistWarningView,
  type LibraryDeletionOutputRowView,
  type LibraryDeletionPreviewModel,
} from "../../../ui/features/library/LibraryDeletionControlView";
import type { Locale } from "../../../ui/i18n/types";
import type { OriginalRelease, OriginalTrack } from "./catalogData";

const frozenDemoPreview = {
  en: "The deletion preview and confirmation are fixed. The request appears in current operations; execution changes prototype data in memory only and deletes no real files.",
  ru: "Предпросмотр и подтверждение удаления зафиксированы. Запрос появится в текущих операциях; выполнение меняет только данные макета в памяти, реальные файлы не удаляются.",
} as const;

export interface DeletionOperation {
  kind?: "library" | "publication" | "artist";
  target: string;
  scope: string;
  publications: number;
  paths: string[];
  libraryReleaseIds?: string[];
  libraryTrackIds?: string[];
  libraryArtistId?: string;
}

type DeletionPreviewInput = {
  locale: Locale;
  title: string;
  positions: number;
  files: number;
  recordings?: number;
  outputs: readonly LibraryDeletionOutputRowView[];
  positionRows?: { id: string; label: string }[];
  artistReleases?: LibraryDeletionPreviewModel["artistReleases"];
  coartistWarnings?: LibraryDeletionPreviewModel["coartistWarnings"];
};

/** Shared demo preview projection for the library deletion control. */
export function buildDeletionPreview({
  locale,
  title,
  positions,
  files,
  recordings,
  outputs,
  positionRows,
  artistReleases,
  coartistWarnings,
}: DeletionPreviewInput): LibraryDeletionPreviewModel {
  const m = (key: CatalogueMessage, values?: Record<string, string | number>) =>
    catalogueMessage(locale, key, values);
  return {
    title,
    artistReleases,
    coartistWarnings,
    positions: positionRows?.length
      ? { title: m("deletionPositions"), items: positionRows }
      : undefined,
    facts: [
      {
        id: "positions",
        label: m("deletionPositions"),
        value: positions.toLocaleString(locale),
      },
      {
        id: "files",
        label: m("deletionFiles"),
        value: files.toLocaleString(locale),
      },
      ...(recordings === undefined
        ? []
        : [
            {
              id: "recordings",
              label: m("deletionRecordings"),
              value: recordings.toLocaleString(locale),
            },
          ]),
    ],
    outputs,
    frozen: frozenDemoPreview[locale],
  };
}

export function artistCoartistWarnings(
  artistId: string,
  artistName: string,
  releases: OriginalRelease[],
  artists: { id: string; name: string }[],
): LibraryDeletionCoartistWarningView[] {
  const nameFor = (id: string | null | undefined) =>
    id ? artists.find((artist) => artist.id === id)?.name : undefined;
  return releases.flatMap((release) => {
    const names = new Set<string>();
    for (const credit of release.credits ?? []) {
      if (credit.artistId === artistId) continue;
      const name =
        credit.credit || credit.name || nameFor(credit.artistId) || undefined;
      if (!name || name === artistName) continue;
      names.add(name);
    }
    for (const track of release.tracks) {
      if (!track.artistId || track.artistId === artistId) continue;
      const name = nameFor(track.artistId);
      if (name) names.add(name);
    }
    if (!names.size) return [];
    return [
      {
        id: release.id,
        releaseTitle: release.title,
        artistNames: [...names],
      },
    ];
  });
}

export function trackLabel(release: OriginalRelease, track: OriginalTrack) {
  return `${release.title} · ${String(track.position).padStart(2, "0")} · ${track.title}`;
}

export function publicationOutputs(
  releases: OriginalRelease[],
  paths: readonly string[],
  trackId?: string,
): LibraryDeletionOutputRowView[] {
  return releases.flatMap((release) =>
    release.tracks.flatMap((track) =>
      (trackId === undefined || track.id === trackId) &&
      track.published &&
      paths.includes(track.published.path)
        ? [
            {
              id: `${release.id}:${track.id}:${track.published.path}`,
              path: track.published.path,
              label: trackLabel(release, track),
            },
          ]
        : [],
    ),
  );
}

export function publicationSelectionPlan(
  tracks: OriginalTrack[],
  releases: OriginalRelease[],
): DeletionOperation {
  const titles = tracks.map((track) => {
    const release = releases.find((item) =>
      item.tracks.some((candidate) => candidate.id === track.id),
    );
    return `${release?.title ?? "Релиз не найден"} · ${String(track.position).padStart(2, "0")} · ${track.title}`;
  });
  return {
    kind: "publication",
    libraryTrackIds: tracks
      .filter((track) => track.published)
      .map((track) => track.id),
    target: `${tracks.length} выбранных публикаций`,
    scope: `Только текущие публикации выбранных позиций (${titles.join("; ")}); позиции медиатеки, композиции, записи провайдера, исходники и другие публикации сохраняются.`,
    publications: tracks.filter((track) => track.published).length,
    paths: tracks.flatMap((track) =>
      track.published ? [track.published.path] : [],
    ),
  };
}

function deletionPlan(
  release: OriginalRelease,
  track?: OriginalTrack,
): DeletionOperation {
  const tracks = track ? [track] : release.tracks;
  return {
    kind: track ? "publication" : "library",
    libraryReleaseIds: track ? [] : [release.id],
    libraryTrackIds: tracks.map((item) => item.id),
    target: track
      ? `${release.title} · ${String(track.position).padStart(2, "0")} · ${track.title}`
      : release.title || "Релиз без названия",
    scope: track
      ? "Только выбранная публикация; позиция, издание, композиция, записи провайдера и другие публикации сохраняются."
      : `${release.tracks.length} позиций релиза и композиции, потерявшие последнюю связь с релизом. Композиции и публикации других релизов, записи провайдера и исходники сохраняются.`,
    publications: tracks.filter((item) => item.published).length,
    paths: tracks.flatMap((item) =>
      item.published ? [item.published.path] : [],
    ),
  };
}

export function deletionRequestSource({
  locale,
  release,
  track,
  onQueue,
  iconOnly,
  triggerLabel,
}: {
  locale: Locale;
  release: OriginalRelease;
  track?: OriginalTrack;
  onQueue: (operation: DeletionOperation) => void;
  iconOnly?: boolean;
  triggerLabel?: string;
}): LibraryPreparedDeletionSource {
  const m = (key: CatalogueMessage, values?: Record<string, string | number>) =>
    catalogueMessage(locale, key, values);
  return {
    key: JSON.stringify([release.id, track?.id]),
    trigger: {
      label: m(track ? "deletePublication" : "deleteAlbum"),
      iconLabel: iconOnly ? (triggerLabel ?? m("deleteAlbum")) : undefined,
    },
    prepare: () => {
      const plan = deletionPlan(release, track);
      const outputs = publicationOutputs([release], plan.paths, track?.id);
      return {
        targetLabel: track
          ? trackLabel(release, track)
          : release.title || m("unnamedRelease"),
        scope: track
          ? m("deletePublicationScope")
          : m("deleteReleaseScope", { count: release.tracks.length }),
        preview: buildDeletionPreview({
          locale,
          title: plan.target,
          positions: track ? 1 : release.tracks.length,
          files: outputs.length,
          outputs,
          positionRows: track
            ? undefined
            : release.tracks.map((item) => ({
                id: item.id,
                label: trackLabel(release, item),
              })),
        }),
        confirm: () => {
          onQueue(plan);
          return "queued";
        },
      };
    },
  };
}
