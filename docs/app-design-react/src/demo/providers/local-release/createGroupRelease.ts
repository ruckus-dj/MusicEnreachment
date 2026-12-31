import { createUUID } from "../../../ui/createUUID";
import {
  GroupRevisionConflict,
  type LocalReleaseDraft,
} from "../../../ui/features/local-release/localReleaseFormModel";
import type { LocalReleaseFormInitialValues } from "../../../ui/features/local-release/useLocalReleaseForm";
import {
  compareSourceFiles,
  readSourceTrackOrder,
} from "../../../ui/features/matching/sourceFileOrder";
import {
  appendDemoLocalRecord,
  commonTag,
  demoRecordingWithCredits,
  localReleaseSuggestions,
  newDemoLocalRecord,
} from "../../fixtures/localReleaseDemo";
import {
  type Assignment,
  type IncomingFiles,
  type IncomingGroup,
  type IncomingReleases,
  type IncomingState,
  usableFile,
} from "../incoming/incomingModel";
import type { CatalogArtist } from "../library/catalogData";
import { releaseDraftToRecord } from "../local-catalog/localCatalogModel";
import {
  type LocalProviderState,
  localProviderReleases,
} from "../local-catalog/localProviderModel";
import { saveMatchingLinks } from "../matching/matchingLinks";

export function groupSources(group: IncomingGroup, files: IncomingFiles) {
  return JSON.stringify(
    group.fileIds.map((id) => {
      const file = files[id];
      return [id, file?.sha256, file?.locations, file?.tags, file?.duration];
    }),
  );
}

export function prepareGroupRelease(
  group: IncomingGroup,
  files: IncomingFiles,
  artists: readonly CatalogArtist[],
  locale?: string,
) {
  const suggested = localReleaseSuggestions(group, files, artists);
  const sources = new Map<string, string>();
  const collator = new Intl.Collator(locale, {
    numeric: true,
    sensitivity: "base",
  });
  const ordered = group.fileIds
    .map((fileId) => ({
      fileId,
      name: files[fileId].name,
      ...readSourceTrackOrder(files[fileId].tags),
    }))
    .sort((a, b) => compareSourceFiles(a, b, "track", collator));
  const initial: LocalReleaseFormInitialValues = {
    ...suggested,
    editionDetails: {
      release_date: commonTag(group, files, "DATE"),
      country: commonTag(group, files, "RELEASECOUNTRY"),
      label: commonTag(group, files, "LABEL"),
      catalog_number: commonTag(group, files, "CATALOGNUMBER"),
      format: commonTag(group, files, "MEDIA"),
    },
    tracks: ordered.map(({ fileId }) => {
      const file = files[fileId];
      const id = createUUID();
      sources.set(id, fileId);
      const names = (tag: string) =>
        (file.tags[tag] ?? []).map((value) => value.trim()).filter(Boolean);
      const orderedNames = names("ARTISTS");
      const sourceArtists = orderedNames.length
        ? orderedNames
        : names("ARTIST");
      return {
        id,
        recordingId: id,
        sourceName: file.name,
        sourceArtists: sourceArtists.length
          ? sourceArtists
          : [suggested.artist],
        titleOverride:
          file.tags.TITLE?.[0]?.trim() || file.name.replace(/\.[^.]+$/, ""),
        durationOverrideMs: Math.round(file.duration * 1000),
      };
    }),
  };
  return { suggested, sources, initial, snapshot: groupSources(group, files) };
}

type Creation = {
  draft: LocalReleaseDraft;
  sources: ReadonlyMap<string, string>;
  groupId: string;
  incoming: IncomingState;
  files: IncomingFiles;
  releases: IncomingReleases;
  localProvider: LocalProviderState;
};

// Stage every write before exposing the new catalog, library and receipt together.
function createGroupRelease({
  draft,
  sources,
  groupId,
  incoming,
  files,
  releases,
  localProvider,
}: Creation) {
  const state = structuredClone(incoming);
  const group = state.groups.find((item) => item.id === groupId);
  if (!group || group.processed || !group.fileIds.length) throw new Error();
  const ids = draft.tracks.map((track) => {
    const id = sources.get(track.id);
    if (!id) throw new Error("Unbound position");
    return id;
  });
  if (
    ids.length !== group.fileIds.length ||
    new Set(ids).size !== ids.length ||
    !group.fileIds.every((id) => ids.includes(id) && usableFile(files[id]))
  )
    throw new Error();

  let catalog = localProvider;
  function artistIds(name: string) {
    if (!name.trim()) return [];
    const existing = catalog.items.artists.find(
      (artist) => artist.name === name.trim(),
    );
    if (existing) return [existing.id];
    const artist = newDemoLocalRecord({ name: name.trim() });
    catalog = appendDemoLocalRecord(catalog, "artists", artist);
    return [artist.id];
  }
  const artistIdsForAlbum = artistIds(draft.groupArtist ?? "");
  const tracks = draft.tracks.map((track, index) => {
    const file = files[ids[index]];
    const recording = newDemoLocalRecord({
      title:
        track.titleOverride ||
        file.tags.TITLE?.[0]?.trim() ||
        file.name.replace(/\.[^.]+$/, ""),
      duration_ms: track.durationOverrideMs,
      artistIds: (track.sourceArtists ?? []).flatMap(artistIds),
    });
    catalog = appendDemoLocalRecord(
      catalog,
      "recordings",
      demoRecordingWithCredits(recording, catalog.items.artists),
    );
    return { ...track, recordingId: recording.id };
  });
  const record = releaseDraftToRecord(
    { ...draft, artistIds: artistIdsForAlbum, tracks },
    undefined,
    catalog.items.artists,
  );
  catalog = appendDemoLocalRecord(catalog, "releases", record);
  const providers = localProviderReleases(catalog);
  const target = providers.find((release) => release.id === record.id);
  if (!target) throw new Error();
  const assignments: Record<string, Assignment> = {};
  for (const [index, track] of target.tracks.entries()) {
    const id = ids[index];
    const evidence = { method: "manual", confidence: null };
    assignments[track.id] = {
      ...evidence,
      sourceIds: [id],
      selectedSourceId: id,
      sourceMeta: { [id]: evidence },
      providerTrackId: null,
      included: true,
    };
  }
  const library = [...releases];
  const saved = saveMatchingLinks(
    {
      groupId,
      mode: "local",
      target,
      assignments,
      inventoryVersion: state.inventoryVersion,
      localReleaseId: null,
    },
    group,
    state,
    files,
    library,
    providers,
  );
  if (!saved || saved.remaining || saved.links !== ids.length)
    throw new Error();
  if (incoming.plan?.groupId !== groupId) {
    state.plan = incoming.plan;
    state.confirmDowngrade = incoming.confirmDowngrade;
  }
  const imported = library.find((item) => item.id === saved.receipt.releaseId);
  if (!imported) throw new Error("Missing library release");
  imported.manual = true;
  group.autoEligible = false;
  group.releaseId = saved.receipt.releaseId;
  group.candidateId = target.id;
  group.mode = "local";
  const checks = state.groups
    .filter(
      (other) =>
        other.id !== groupId &&
        !other.processed &&
        other.fileIds.length &&
        !library.some(
          (item) => item.provider === "Local" && item.id === other.releaseId,
        ) &&
        !state.receipts.some(
          (receipt) =>
            receipt.groupId === other.id &&
            library.some(
              (item) =>
                item.id === receipt.releaseId && item.provider === "Local",
            ),
        ),
    )
    .map((other) => other.id);
  saved.receipt.localCreation = { method: "manual", checkGroupIds: checks };
  state.notice = "";
  state.noticeDescriptor = null;
  state.uiNotice = {
    namespace: "library",
    id: "localReleaseCreated",
    params: { title: target.title, count: saved.links, checks: checks.length },
  };
  const artistSet = new Set([
    imported.artistId,
    ...imported.tracks.flatMap((track) => [
      track.artistId,
      ...(track.recordingCredits ?? []).map((credit) => credit.artistId),
    ]),
  ]);
  const artists = catalog.items.artists.filter((item) =>
    artistSet.has(item.id),
  );
  return {
    catalog,
    library,
    state,
    artists,
    releaseId: saved.receipt.releaseId,
  };
}

// One command per mounted group draft. A repeated delivery returns the same
// receipt even before React has rendered the new group state.
export function groupReleaseCommand(version: number) {
  let accepted: string | undefined;
  let attempted = false;
  return (
    input: Creation,
    commit: (next: ReturnType<typeof createGroupRelease>) => void,
  ) => {
    if (accepted) return accepted;
    const first = !attempted;
    attempted = true;
    if (
      version !== input.incoming.inventoryVersion ||
      (first && input.groupId === "hours")
    ) {
      version = input.incoming.inventoryVersion;
      throw new GroupRevisionConflict();
    }
    const result = createGroupRelease(input);
    if (first && input.groupId === "mix") throw new Error("Simulated rollback");
    commit(result);
    accepted = result.releaseId;
    return accepted;
  };
}
