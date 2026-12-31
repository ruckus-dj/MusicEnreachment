import { createUUID } from "../../ui/createUUID";
import type { ReleaseCheckHit } from "../../ui/features/local-release/LocalReleaseEditor";
import type {
  IncomingFiles,
  IncomingGroup,
  IncomingReleases,
  IncomingState,
} from "../providers/incoming/incomingModel";
import {
  type CatalogArtist,
  trackNumberLabel,
} from "../providers/library/catalogData";
import type {
  LocalProviderRecord,
  LocalProviderState,
  LocalProviderType,
} from "../providers/local-catalog/localProviderModel";
import {
  matchingArtistCredit,
  matchingEditionDetails,
} from "../providers/matching/matchingSearch";

const normalize = (value: string) =>
  value.normalize("NFC").trim().replace(/\s+/gu, " ").toLowerCase();

export function commonTag(
  group: IncomingGroup,
  files: IncomingFiles,
  key: string,
) {
  const distinct = new Map<string, string>();
  for (const id of group.fileIds) {
    for (const value of files[id]?.tags?.[key] ?? []) {
      if (value.trim()) distinct.set(normalize(value), value.trim());
    }
  }
  return distinct.size === 1 ? distinct.values().next().value : undefined;
}

export function localReleaseSuggestions(
  group: IncomingGroup,
  files: IncomingFiles,
  artists: readonly CatalogArtist[],
) {
  return {
    artist:
      commonTag(group, files, "ALBUMARTIST") ??
      artists.find((artist) => artist.id === group.artistId)?.name ??
      "",
    title: commonTag(group, files, "ALBUM") ?? group.title,
  };
}

export function checkDemoReleases(
  providers: IncomingReleases,
  artists: readonly CatalogArtist[],
  artistQuery: string,
  titleQuery: string,
): ReleaseCheckHit[] {
  const title = normalize(titleQuery);
  const artist = normalize(artistQuery);
  if (!title) return [];
  return providers.flatMap((release) => {
    const name =
      release.credits
        ?.map((credit) => credit.credit || credit.name)
        .join(" ") ||
      artists.find((candidate) => candidate.id === release.artistId)?.name ||
      "";
    if (
      !normalize(release.title).includes(title) ||
      (artist && !normalize(name).includes(artist))
    )
      return [];
    const details = matchingEditionDetails(release);
    return [
      {
        id: release.id,
        title: release.title,
        artist: matchingArtistCredit(release, artists),
        provider: release.provider ?? "MusicBrainz",
        year: details.date,
        disambiguation: details.disambiguation,
        country: details.country,
        catalog: details.labels[0]?.catalogNumber,
        trackCount: details.trackCount || undefined,
        mediaCount: details.mediaCount || undefined,
        tracks: release.tracks.map((track) => ({
          id: track.id,
          number: trackNumberLabel(release, track),
          title: track.title,
          artist:
            track.recordingCredits
              ?.map((credit) => credit.creditName + (credit.joinPhrase ?? ""))
              .join("") ||
            artists.find((item) => item.id === track.artistId)?.name,
          durationMs:
            track.duration == null ? undefined : track.duration * 1000,
        })),
      },
    ];
  });
}

export function findDemoRecordings(
  recordings: readonly LocalProviderRecord[],
  query: string,
) {
  const title = normalize(query);
  return title
    ? recordings.filter((item) => normalize(item.title ?? "").includes(title))
    : [];
}

export function findDemoArtists(
  artists: readonly LocalProviderRecord[],
  query: string,
) {
  const name = normalize(query);
  return name
    ? artists.filter((item) => normalize(item.name ?? "").includes(name))
    : [];
}

export function demoRecordingWithCredits(
  recording: LocalProviderRecord,
  artists: readonly LocalProviderRecord[],
): LocalProviderRecord {
  if (recording.credits?.length || !recording.artistIds?.length)
    return recording;
  return {
    ...recording,
    credits: recording.artistIds.flatMap((artistId, index, ids) => {
      const artist = artists.find((item) => item.id === artistId);
      return artist?.name
        ? [
            {
              artistId,
              creditName: artist.name,
              joinPhrase: index + 1 < ids.length ? ", " : "",
            },
          ]
        : [];
    }),
  };
}

export function newDemoLocalRecord(
  data: Omit<LocalProviderRecord, "id" | "key" | "provider">,
): LocalProviderRecord {
  const key = createUUID();
  return { ...data, id: `local-${key}`, key, provider: "Local" };
}

export function appendDemoLocalRecord(
  state: LocalProviderState,
  kind: LocalProviderType,
  record: LocalProviderRecord,
): LocalProviderState {
  return {
    ...state,
    items: { ...state.items, [kind]: [...state.items[kind], record] },
  };
}

export function selectDemoRelease(
  state: IncomingState,
  groupId: string,
  release: Pick<ReleaseCheckHit, "id" | "title">,
): IncomingState {
  if (!state.groups.some((group) => group.id === groupId)) return state;
  return {
    ...state,
    groups: state.groups.map((group) =>
      group.id === groupId
        ? {
            ...group,
            mode: "provider",
            candidateId: release.id,
          }
        : group,
    ),
    groupId,
    selectedFile: null,
    selectedTarget: null,
    plan: state.plan?.groupId === groupId ? null : state.plan,
    confirmDowngrade:
      state.plan?.groupId === groupId ? false : state.confirmDowngrade,
    notice: "",
    noticeDescriptor: null,
    uiNotice: {
      namespace: "library",
      id: "localReleaseSelected",
      params: { title: release.title },
    },
  };
}
