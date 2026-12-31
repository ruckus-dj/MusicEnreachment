import { createUUID } from "../../api/client/uuid";
import type {
  IncomingFileResponse,
  IncomingGroupResponse,
  SourceLocationDetailResponse,
} from "../../api/generated/client.schemas";
import {
  GroupRevisionConflict,
  type LocalReleaseDraft,
} from "../../ui/features/local-release/localReleaseFormModel";
import type { LocalReleaseFormInitialValues } from "../../ui/features/local-release/useLocalReleaseForm";
import { compareSourceFiles } from "../../ui/features/matching/sourceFileOrder";
import {
  incomingSourceFileName,
  matchingSourceLocation,
  readIncomingSourceTrackOrder,
} from "../incoming/apiMatchingSources";
import {
  fileTagValues,
  localReleaseSuggestions,
  uniqueTag,
} from "./localReleaseSuggestions";

type ReadAnalysis = (
  rootId: string,
  locationId: string,
) => SourceLocationDetailResponse | null | undefined;

function sourceDuration(
  file: IncomingFileResponse,
  readAnalysis?: ReadAnalysis,
) {
  if (!readAnalysis) return null;
  // capture_analysis_id identifies the metadata result, not the audio probe.
  for (const location of file.locations ?? []) {
    const detail = readAnalysis(location.root_id, location.location_id);
    if (
      !detail?.result ||
      detail.analysis_state !== "analyzed" ||
      detail.probe_status !== "audio" ||
      detail.media_variant_id !== file.variant_id ||
      detail.root_id !== location.root_id ||
      detail.location_id !== location.location_id ||
      detail.relative_path !== location.relative_path ||
      detail.size_bytes !== location.size_bytes ||
      detail.mtime !== location.mtime
    )
      continue;
    const duration =
      detail.result.container.duration_ms ??
      detail.result.streams?.find((stream) => stream.duration_ms != null)
        ?.duration_ms;
    if (duration != null && Number.isSafeInteger(duration) && duration >= 0)
      return duration;
  }
  return null;
}

export function prepareGroupRelease(
  group: IncomingGroupResponse,
  files: readonly IncomingFileResponse[],
  authorityRevision: number,
  readAnalysis?: ReadAnalysis,
  locale?: string,
) {
  const members = group.members ?? [];
  const ids = new Set(members);
  if (
    !group.id ||
    !group.revision.trim() ||
    !Number.isSafeInteger(authorityRevision) ||
    authorityRevision < 0 ||
    group.unready_members?.length ||
    !members.length ||
    ids.size !== members.length
  )
    throw new GroupRevisionConflict();

  const byId = new Map<string, IncomingFileResponse>();
  for (const file of files) {
    if (!ids.has(file.variant_id)) continue;
    if (byId.has(file.variant_id)) throw new GroupRevisionConflict();
    byId.set(file.variant_id, file);
  }
  const sources = members.map((id) => {
    const file = byId.get(id);
    if (!id || !file) throw new GroupRevisionConflict();
    return file;
  });
  const suggested = localReleaseSuggestions(sources);
  const collator = new Intl.Collator(locale, {
    numeric: true,
    sensitivity: "base",
  });
  const ordered = sources
    .map((file) => {
      const sourceName = incomingSourceFileName(
        matchingSourceLocation(file)?.relative_path,
      );
      return {
        file,
        sourceName,
        name: sourceName ?? file.variant_id,
        ...readIncomingSourceTrackOrder({ ...file.tags, ...file.display_tags }),
      };
    })
    .sort((a, b) => compareSourceFiles(a, b, "track", collator));
  const tracks = ordered.map(({ file, sourceName }) => {
    const id = file.variant_id;
    const artists = fileTagValues(file, "ARTISTS");
    const names = artists.length ? artists : fileTagValues(file, "ARTIST");
    if (!names.length && suggested.artist) names.push(suggested.artist);
    return {
      id,
      recordingId: id,
      sourceName,
      sourceArtists: names,
      titleOverride:
        fileTagValues(file, "TITLE")[0] ||
        sourceName?.replace(/\.[^.]+$/, "") ||
        sourceName ||
        "",
      durationOverrideMs: sourceDuration(file, readAnalysis),
    };
  });
  const initial: LocalReleaseFormInitialValues = {
    ...suggested,
    editionDetails: {
      release_date: uniqueTag(sources, "DATE"),
      country: uniqueTag(sources, "RELEASECOUNTRY"),
      label: uniqueTag(sources, "LABEL"),
      catalog_number: uniqueTag(sources, "CATALOGNUMBER"),
      format: uniqueTag(sources, "MEDIA"),
    },
    tracks: structuredClone(tracks),
  };
  return {
    groupId: group.id,
    groupRevision: group.revision,
    authorityRevision,
    suggested,
    initial,
    sources: new Map(tracks.map((track) => [track.id, track])),
    snapshot: JSON.stringify(
      sources.map((file) => [
        file.variant_id,
        file.capture_analysis_id,
        file.capture_identity,
        file.locations,
        file.tags,
        file.display_tags,
      ]),
    ),
  };
}

type Prepared = ReturnType<typeof prepareGroupRelease>;

type GroupReleaseBody = ReturnType<typeof groupReleaseBody>;

function groupReleaseBody(
  prepared: Prepared,
  draft: LocalReleaseDraft,
  requestId: string,
) {
  const artist = draft.groupArtist?.trim();
  if (!artist || !draft.title.trim() || !requestId)
    throw new Error("Incomplete Local release");
  const remaining = new Map(prepared.sources);
  const tracks = draft.tracks.map((track) => {
    const source = remaining.get(track.id);
    if (!source || track.recordingId !== source.recordingId)
      throw new GroupRevisionConflict();
    remaining.delete(track.id);
    const title = track.titleOverride.trim() || source.titleOverride;
    const duration =
      track.durationOverrideMs === "" ? null : track.durationOverrideMs;
    if (
      !title ||
      (duration != null && (!Number.isSafeInteger(duration) || duration < 0))
    )
      throw new Error("Invalid Local release track");
    return {
      file_member_id: source.id,
      title,
      artists: (track.sourceArtists ?? [])
        .map((name) => name.trim())
        .filter(Boolean),
      ...(duration == null ? {} : { duration_ms: duration }),
    };
  });
  if (remaining.size || !tracks.length) throw new GroupRevisionConflict();
  return {
    request_id: requestId,
    expected_group_revision: prepared.groupRevision,
    expected_authority_revision: prepared.authorityRevision,
    title: draft.title.trim(),
    release_group_title: draft.release_group_title.trim(),
    artist,
    release_group_primary_type: draft.primaryType,
    release_group_secondary_types: draft.secondaryTypes,
    language: draft.language,
    script: draft.script,
    genres: draft.genres,
    edition: draft.edition,
    tracks,
  };
}

// A rejected promise means delivery is uncertain. Only a definitive server
// rejection releases the original request for editing or revision refresh.
type Outcome =
  | { kind: "accepted"; releaseId: string }
  | { kind: "conflict" | "rejected" };

type Send = (body: GroupReleaseBody) => Promise<Outcome>;

type Pending = {
  prepared: Prepared;
  draft: LocalReleaseDraft;
  body: GroupReleaseBody;
  inFlight?: Promise<string>;
};

function uncertain() {
  return Object.assign(new Error("Local release delivery uncertain"), {
    outcomeUncertain: true,
  });
}

function revisionKey(prepared: Prepared) {
  return JSON.stringify([
    prepared.groupId,
    prepared.groupRevision,
    prepared.authorityRevision,
  ]);
}

// One owner per incoming workspace, shared by its successive editors.
export function createGroupReleaseOwner() {
  const pending = new Map<string, Pending>();
  const accepted = new Map<string, { intent: string; releaseId: string }>();

  function recover(groupId: string) {
    const attempt = pending.get(groupId);
    if (!attempt) return;
    return structuredClone({
      prepared: attempt.prepared,
      draft: attempt.draft,
    });
  }

  async function submit(attempt: Pending, send: Send) {
    let result: Outcome;
    try {
      result = await send(structuredClone(attempt.body));
    } catch {
      throw uncertain();
    }
    if (result.kind === "accepted") {
      if (!result.releaseId) throw uncertain();
      accepted.set(revisionKey(attempt.prepared), {
        intent: JSON.stringify(attempt.draft),
        releaseId: result.releaseId,
      });
      pending.delete(attempt.prepared.groupId);
      return result.releaseId;
    }
    pending.delete(attempt.prepared.groupId);
    if (result.kind === "conflict") throw new GroupRevisionConflict();
    throw new Error("Local release rejected");
  }

  function command(prepared: Prepared) {
    let revision = prepared;
    return async (
      draft: LocalReleaseDraft,
      current: Prepared | undefined,
      send: Send,
    ) => {
      const { groupId } = prepared;
      if (current && current.groupId !== groupId)
        throw new GroupRevisionConflict();
      const receipt = accepted.get(revisionKey(revision));
      if (receipt) {
        if (receipt.intent !== JSON.stringify(draft))
          throw new GroupRevisionConflict();
        return receipt.releaseId;
      }
      let attempt = pending.get(groupId);
      if (attempt) {
        if (JSON.stringify(attempt.draft) !== JSON.stringify(draft))
          throw uncertain();
        revision = attempt.prepared;
      } else {
        if (!current || current.snapshot !== prepared.snapshot)
          throw new GroupRevisionConflict();
        if (
          current.groupRevision !== revision.groupRevision ||
          current.authorityRevision !== revision.authorityRevision
        ) {
          revision = {
            ...prepared,
            groupRevision: current.groupRevision,
            authorityRevision: current.authorityRevision,
          };
          throw new GroupRevisionConflict();
        }
        attempt = structuredClone({
          prepared: revision,
          draft,
          body: groupReleaseBody(revision, draft, createUUID()),
        });
        pending.set(groupId, attempt);
      }
      const active = attempt;
      active.inFlight ??= submit(active, send).finally(() => {
        active.inFlight = undefined;
      });
      return active.inFlight;
    };
  }

  return { command, recover };
}
