import { useMemo, useRef, useState } from "react";
import { createUUID } from "../../../ui/createUUID";
import type { EntityRematchModel } from "../../../ui/features/library/EntityRematchView";
import type {
  IdentityIntent,
  IdentityPreview,
} from "../../../ui/features/library/RecordingIdentity";
import type {
  MatchBlocker,
  PairImpact,
  ReleaseRematchModel,
} from "../../../ui/features/library/ReleaseRematchView";
import type { Locale } from "../../../ui/i18n/types";
import {
  type CatalogArtist,
  type OriginalRelease,
  type OriginalTrack,
  originalProviders,
  originalReleases,
  trackNumberLabel,
} from "./catalogData";
import {
  type CatalogOperationReader,
  type CatalogRequest,
  catalogSearch,
  type SearchState,
} from "./catalogSearch";
import {
  type CatalogConfirmation,
  type CatalogIntent,
  type CatalogRefresh,
  type IdentityConfirmation,
  metadataKey,
  planToken,
  useCommandReceipts,
} from "./commandReceipts";
import { demoMusicBrainzEntityId } from "./musicBrainzLinks";
import {
  identityChoices,
  identityId,
  identityIntent,
  identityPlan,
  replaceBinding,
} from "./recordingIdentity";
import {
  compareRecording,
  editionKey,
  freezeMap,
  type LocalItems,
  ownsRecording,
  providerRecording,
  recordingBound,
  type SourceMap,
  targetId,
} from "./sourceMaps";
import {
  ownsMusicBrainzEdition,
  type useDemoLibraryProviderRefresh,
} from "./useDemoLibraryProviderRefresh";

type Mapping = Record<string, string>;
type CatalogImpact = Omit<
  PairImpact,
  | "id"
  | "assignmentBefore"
  | "assignmentAfter"
  | "recordingBound"
  | "needsApproval"
  | "currentRecording"
  | "proposedRecording"
  | "originUnknown"
> & {
  position_id: string;
  assignment_before: PairImpact["assignmentBefore"];
  assignment_after: PairImpact["assignmentAfter"];
  recording_bound: boolean;
  needs_approval: boolean;
  origin_unknown: boolean;
  current_recording?: PairImpact["currentRecording"];
  proposed_recording?: PairImpact["proposedRecording"];
};

function presentImpact({
  position_id,
  assignment_before,
  assignment_after,
  recording_bound,
  needs_approval,
  current_recording,
  proposed_recording,
  origin_unknown,
  ...impact
}: CatalogImpact): PairImpact {
  return {
    ...impact,
    id: position_id,
    assignmentBefore: assignment_before,
    assignmentAfter: assignment_after,
    recordingBound: recording_bound,
    needsApproval: needs_approval,
    currentRecording: current_recording,
    proposedRecording: proposed_recording,
    originUnknown: origin_unknown,
  };
}

type Draft = {
  provider: string;
  retained: string[];
  pairs: Mapping;
  explicit: string[];
  snapshot: symbol;
  graphVersion?: symbol;
  preview?: {
    version: symbol;
    token: string;
    intent: CatalogIntent;
    request: CatalogIntent;
    pairs: CatalogImpact[];
    blockers: MatchBlocker[];
  };
  replace?: boolean;
};
type RefreshResult =
  | "pending"
  | "failed"
  | "stale"
  | "incomplete"
  | "preview_required";
type RefreshStatus = {
  request_id: string;
  lookup_operation_id: string;
  operation_id: string;
  edition_id: string;
  mbid: string;
  result: RefreshResult;
  response_saved: boolean;
  state: string;
  stage: string;
};
const editionId = (key: string) => identityId("musicbrainz/edition", key);
type Lookup = {
  independent?: boolean;
  release_id: string;
  registration?: {
    request_id: string;
    operation_id: string;
    result?: RefreshResult;
  };
  operation_id: string;
  refresh_token: string;
  candidate: string;
  edition_id: string;
  mbid: string;
  action: "standard" | "accepted" | "unavailable";
  revision?: string;
  version: symbol;
  phase: "refresh_required" | "busy" | "submitted" | "stale";
};
type RefreshAction = Pick<
  Lookup,
  "edition_id" | "mbid" | "action" | "refresh_token"
>;
type State = {
  search?: SearchState & { graphEdition?: string; graphVersion?: symbol };
  lookup?: Lookup;
  incompleteGraph?: string;
  selected?: string;
  drafts?: Record<string, Draft>;
  identity?: string;
  requested?: IdentityIntent;
  card?: {
    version: symbol;
    intent: IdentityIntent;
    current: () => boolean;
    operation_id: string;
    state: "queued" | "running" | "failed" | "succeeded";
  };
  checked?: {
    version: symbol;
    plan: IdentityPreview;
    current: () => boolean;
    accepted: boolean;
  };
  originalIdentity?: string;
  targetIdentity?: string;
};

function label(release: OriginalRelease, track: OriginalTrack) {
  return trackNumberLabel(release, track) + " · " + track.title;
}

function provenMap(map: SourceMap, id: string) {
  const pair = map.positions[id];
  return (
    !!map.provider &&
    !!map.edition &&
    (pair === null || !!pair) &&
    Object.hasOwn(map.positions, id) &&
    map.revision ===
      freezeMap(map.provider, map.edition, { ...map.positions }, map.year)
        .revision
  );
}

function protectedRecording(release: OriginalRelease, track: OriginalTrack) {
  // Fixture genre lists are provider data. The editor records even explicit
  // clears in metadata and comparison overrides.
  const baseline = originalReleases
    .find((r) => r.id === release.id)
    ?.tracks.find((item) => item.id === track.id);
  return !!(
    Object.keys(track.recordingMetadata ?? {}).length ||
    Object.keys(track.recordingComparisonOverrides ?? {}).length ||
    Object.values(track.recordingScalarIntent ?? {}).some(
      (intent) => intent && intent.state !== "absent",
    ) ||
    track.recordingGenreRefs ||
    track.recordingCredits ||
    track.recordingComposition ||
    track.recordingContributors ||
    track.recordingArtistCredit ||
    track.recordingTitle !== baseline?.recordingTitle ||
    JSON.stringify(track.recordingGenres ?? []) !==
      JSON.stringify(baseline?.recordingGenres ?? [])
  );
}

// Each synthetic catalogue owns two editions per album. The edition and
// position keys deliberately repeat across providers.
function candidates(
  releases: OriginalRelease[],
  album: OriginalRelease,
  catalogs: string[],
) {
  const other = releases.find(
    (r) => r.id !== album.id && r.tracks.some((t) => t.published),
  );
  return catalogs
    .filter((name) => name === "Local" || name === "MusicBrainz")
    .flatMap((provider) => {
      function option(
        owner: OriginalRelease,
        code: string,
        tracks = owner.tracks,
      ) {
        const key = editionKey(owner, provider, code);
        const native =
          provider === "MusicBrainz" && key === owner.providerId
            ? originalProviders.find((item) => item.id === key)
            : undefined;
        const targets = native
          ? native.tracks.map((track) => ({
              id: track.id,
              label: label(native, track),
              original: owner.tracks.find(
                (position) => position.providerTrackId === track.id,
              )?.id,
            }))
          : tracks.map((track) => ({
              id: targetId(owner, provider, key, track),
              label: label(owner, track),
              original: track.id,
            }));
        return {
          id: JSON.stringify([provider, key]),
          release: {
            ...owner,
            provider,
            id: key,
            providerId: key,
            tracks,
            catalog: [owner.catalog, code].filter(Boolean).join(" · "),
            year:
              key === "north/A" && provider === "Local" ? "2022" : owner.year,
          },
          key,
          foreign: owner !== album,
          edition: {
            provider,
            title: owner.title,
            year:
              key === "north/A" && provider === "Local" ? "2022" : owner.year,
            catalog: [owner.catalog, code].filter(Boolean).join(" · "),
            trackCount: targets.length,
          },
          targets,
        };
      }
      return [
        option(album, "A"),
        option(album, "B"),
        option(album, "EP", album.tracks.slice(0, -1)),
        ...(other ? [option(other, "A")] : []),
      ];
    });
}

export function usePublishedMatching(
  releases: OriginalRelease[],
  catalogs: string[],
  threshold: number,
  revision: number,
  locale: Locale,
  save: (previous: OriginalRelease[], next: OriginalRelease[]) => boolean,
  protection: {
    version: object;
    musicBrainzBaseURL?: string;
    readCatalogOperation?: CatalogOperationReader;
    startCatalog?: (body: CatalogRequest) => { operation_id: string };
    readRefreshAction?: (
      release: string,
      operation: string,
      action: RefreshAction,
    ) => RefreshAction;
    startRefresh?: (
      request: CatalogRefresh,
    ) =>
      | { operation_id: string }
      | { status: 409; detail: "catalog_match_busy" };
    artists?: CatalogArtist[];
    unsupported?: boolean;
    publicationCatalog?: () => import("../publication/libraryPublicationDemo").DemoPublicationCatalog;
    publicationActive?: (releaseId: string, positionId: string) => boolean;
    startRecordingLookup?: (
      releaseId: string,
      draft: Omit<IdentityIntent, "release_id" | "provider"> & {
        provider: "musicbrainz";
      },
    ) => { operation_id: string };
    readRecordingOperation?: (id: string) => {
      state: NonNullable<State["card"]>["state"];
    };
    localItems?: LocalItems;
    current: () => boolean;
    uses: (release: OriginalRelease, provider: string) => boolean;
    maps: (
      release: OriginalRelease,
      provider: string,
    ) => {
      active: SourceMap;
      album: SourceMap;
      pins: Record<string, SourceMap>;
      pending?: Record<string, SourceMap>;
      held: boolean;
      heldPositions?: readonly string[];
    };
  },
  standardRefresh?: ReturnType<typeof useDemoLibraryProviderRefresh>,
  readRefresh?: (requestId: string) => RefreshResult | RefreshStatus,
) {
  const [states, setStates] = useState<Record<string, State>>({});
  const matches = useCommandReceipts("catalog_match");
  const refreshes = useCommandReceipts("catalog_refresh");
  // Only a completed refresh can populate the graph for a catalogue revision.
  const graphs = useRef(
    new Map<string, { revision: number; complete: boolean }>(),
  );
  const identities = useCommandReceipts("recording_identity");
  const ru = locale === "ru";
  const policy = JSON.stringify([
    catalogs,
    threshold,
    revision,
    protection.musicBrainzBaseURL,
  ]);
  const version = useMemo(
    () => Symbol(),
    [releases, policy, protection.version],
  );
  const live = useRef({ version, states, standardRefresh, protection });
  live.current = { version, states, standardRefresh, protection };
  return (album: OriginalRelease) => {
    if (!album.tracks.some((track) => track.published)) return;
    const state = states[album.id] ?? {};
    const identityRelease = identityId("release", album.id);
    const matchCommand = matches(identityRelease);
    const identityCommand = identities(identityRelease);
    const awaitingReceipt = identityCommand.receipt?.status === "unknown";
    function update(change: Partial<State>) {
      if (live.current.states !== states || live.current.version !== version)
        return;
      const next = { ...states, [album.id]: { ...state, ...change } };
      live.current.states = next;
      setStates(next);
    }
    const editions = candidates(releases, album, catalogs);
    const candidate = state.selected ?? "";
    const target = editions.find((item) => item.id === candidate);
    const provider = target?.edition.provider ?? "";
    const prior = album.catalogueMatches?.[provider];
    const maps = protection.maps(album, provider);
    const samePair = (id: string, pair: string) =>
      maps.active.provider === provider &&
      maps.active.edition === target?.key &&
      maps.active.positions[id] === pair;
    function assignmentBefore(
      track: OriginalTrack,
    ): PairImpact["assignmentBefore"] {
      if (!maps.active.positions[track.id]) return null;
      if (
        track.positionProviderLinks?.some((link) => link.provider === provider)
      )
        return "manual";
      return prior?.assignments?.[track.id] ?? "automatic";
    }
    const acceptedMaps = [
      maps.album,
      ...Object.values(maps.pins),
      ...Object.values(maps.pending ?? {}),
    ];
    const used = acceptedMaps.filter(
      (map) => map.provider === provider && !!map.edition,
    );
    const describe = (map: SourceMap, id: string) =>
      [
        map.provider,
        map.edition,
        map.positions[id] ?? (ru ? "нет пары" : "coverage gap"),
      ].join(" · ");
    const draft = state.drafts?.[candidate];
    // Search clears the candidate while waiting. Track the album's M19 graph
    // independently so that even a failed refresh invalidates older reads.
    const activeRefresh = standardRefresh?.(album.id);
    const graph =
      provider === "MusicBrainz" && activeRefresh?.edition === target?.key
        ? activeRefresh
        : undefined;
    const graphPending = !!graph?.action.disabled;
    const graphVersion = graph?.graphVersion;
    const graphCurrent = () => !graph || (!graphPending && graph.sameGraph());
    function edit(value: Draft) {
      if (!graphCurrent()) return;
      update({ drafts: { ...state.drafts, [candidate]: value } });
    }
    const stale =
      !!draft &&
      (draft.snapshot !== version ||
        draft.graphVersion !== graphVersion ||
        graphPending);
    function conflicts(target: (typeof editions)[number]) {
      const provider = target.edition.provider;
      return (
        target.foreign ||
        releases.some((r) => {
          const link = r.catalogueMatches?.[provider];
          if (r.id === album.id) return false;
          const other = protection.maps(r, provider);
          const owned = [
            other.active,
            other.album,
            ...Object.values(other.pins),
            ...Object.values(other.pending ?? {}),
          ].filter((map) => map.provider === provider);
          return (
            [link, ...owned].some(
              (map) =>
                map &&
                (map.edition === target.key ||
                  target.targets.some((t) =>
                    Object.values(map.positions).includes(t.id),
                  )),
            ) ||
            r.tracks.some((track) =>
              track.positionProviderLinks?.some(
                (binding) =>
                  binding.provider === provider &&
                  target.targets.some((t) => t.id === binding.id),
              ),
            )
          );
        })
      );
    }
    const conflict = target && conflicts(target);
    const lost = [
      ...(draft?.retained ?? []),
      ...Object.keys(prior?.positions ?? {}),
      ...used.flatMap((map) => Object.keys(map.positions)),
    ].some((id) => !album.tracks.some((t) => t.id === id));
    const incomplete =
      target &&
      (target.targets.length < album.tracks.length ||
        new Set(target.targets.map((row) => row.id)).size !==
          target.targets.length ||
        new Set(album.tracks.map((row) => row.id)).size !==
          album.tracks.length);
    const replacesEdition =
      target && used.some((map) => map.edition !== target.key);
    const blockers: MatchBlocker[] = [];
    if (replacesEdition)
      blockers.push({
        position_id: "00000000-0000-0000-0000-000000000000",
        code: "edition_retained",
      });
    function pendingProof(id: string) {
      const source = maps.pending?.[id];
      const held =
        maps.held &&
        (!maps.heldPositions?.length ||
          maps.heldPositions.includes(id) ||
          maps.heldPositions.some(
            (position) => !album.tracks.some((row) => row.id === position),
          ));
      const pending_source = metadataKey(source, id);
      const proven =
        !held && !!source && !!pending_source && provenMap(source, id);
      return {
        pending: held || !!source,
        pending_proven: proven,
        pending_source,
        pendingLabel:
          source && pending_source ? describe(source, id) : undefined,
      };
    }
    for (const track of album.tracks) {
      const { id, published } = track;
      const current = published?.sourceReference;
      const block = (code: MatchBlocker["code"]) =>
        blockers.push({ position_id: id, code });
      const proof = pendingProof(id);
      if (proof.pending && !proof.pending_proven) block("pending_unverified");
      const missingMap = [
        maps.album.edition ? maps.album : undefined,
        maps.pins[id],
        maps.pending?.[id],
      ].some((map) => map && !provenMap(map, id));
      // A legacy CURRENT has unknown provenance. Its stored file and tags can
      // still be retained verbatim without inferring any provider binding.
      if (
        missingMap ||
        !track.libraryRecordingId?.trim() ||
        (published && !metadataKey(maps.pins[id] ?? maps.album, id)) ||
        (published &&
          (!published.path ||
            !published.tags ||
            (current &&
              (!Number.isSafeInteger(current.generation) ||
                current.generation < 1 ||
                !Number.isSafeInteger(current.epoch) ||
                current.epoch < 1 ||
                current.epoch !== (current.map.epoch ?? 1) ||
                !provenMap(current.map, id) ||
                current.pair !== current.map.positions[id]))))
      )
        block("missing_proof");
      const bindings =
        track.positionProviderLinks?.filter(
          (item) => item.provider === provider,
        ) ?? [];
      if (
        bindings.length > 1 ||
        bindings.some(
          (item) => !item.id || (prior && prior.positions[id] !== item.id),
        )
      )
        block("foreign_binding");
    }
    const refreshCommand = refreshes(identityRelease);
    const lookup = state.lookup;
    const registration = lookup?.registration;
    const result = registration?.result;
    const receipt = registration ? refreshCommand.receipt : undefined;
    const standardResult =
      lookup?.action === "standard"
        ? standardRefresh?.(album.id, lookup)
        : undefined;
    const sent =
      (!!registration && (!result || result === "pending")) ||
      !!standardResult?.action.disabled;
    const refreshed =
      (!registration &&
        !lookup?.independent &&
        lookup?.phase === "refresh_required" &&
        !!standardResult?.fresh) ||
      result === "preview_required";
    const retry =
      !sent &&
      !refreshed &&
      (result === "stale" ||
        result === "failed" ||
        lookup?.phase === "stale" ||
        lookup?.phase === "busy");
    const graphKey = (
      grant: Pick<Lookup, "action" | "mbid" | "revision">,
      selected = candidate,
    ) =>
      JSON.stringify([
        identityRelease,
        selected,
        grant.action,
        grant.mbid,
        grant.revision,
      ]);
    function refreshedGraph(edition: string) {
      return { revision, complete: edition !== "p-japan" };
    }
    // Synthetic lookup service. Only these native editions have an expired
    // graph. The original Rooms owner retired, leaving its accepted map.
    function authority(selected = candidate, required = lookup?.independent) {
      const target = editions.find((item) => item.id === selected);
      const provider = target?.edition.provider;
      if (
        !target ||
        provider !== "MusicBrainz" ||
        (!required &&
          (target.foreign ||
            target.key !== album.providerId ||
            !["p-rooms", "p-signals", "p-japan"].includes(target.key)))
      )
        return;
      const mbid = demoMusicBrainzEntityId("release", target.key);
      if (!mbid) return;
      const current = live.current.protection.maps(album, provider);
      const owner = ownsMusicBrainzEdition(album, current.active, target.key);
      const accepted = [current.album, ...Object.values(current.pins)].find(
        (map) =>
          map.provider === provider &&
          map.edition === target.key &&
          Object.values(map.positions).some(Boolean) &&
          album.tracks.every((track) => provenMap(map, track.id)) &&
          Object.keys(map.positions).length === album.tracks.length,
      );
      let action: Lookup["action"] = "unavailable";
      if (!conflicts(target) && !current.held && catalogs.includes(provider)) {
        if (
          owner &&
          live.current.standardRefresh?.(album.id, {
            edition_id: target.key,
            mbid,
          })
        )
          action = "standard";
        if (!owner && accepted) action = "accepted";
      }
      const map = owner ? current.active : accepted;
      return {
        edition_id: target.key,
        mbid,
        action,
        revision: map && JSON.stringify([map.revision, map.epoch]),
      };
    }
    function readGrant(
      info: NonNullable<ReturnType<typeof authority>>,
      selected: string,
      operation_id: string,
      independent: boolean,
    ): Lookup {
      const expected = {
        action: info.action,
        edition_id: editionId(info.edition_id),
        mbid: info.mbid,
        refresh_token: info.action === "unavailable" ? "" : planToken(),
      };
      const action =
        live.current.protection.readRefreshAction?.(
          identityRelease,
          operation_id,
          { ...expected },
        ) ?? expected;
      const valid =
        action.edition_id === expected.edition_id &&
        action.mbid === expected.mbid &&
        action.action === expected.action &&
        (action.action === "unavailable" ||
          /^[a-f0-9]{64}$/.test(action.refresh_token));
      return {
        ...info,
        release_id: identityRelease,
        candidate: selected,
        version,
        operation_id,
        independent,
        phase: valid ? "refresh_required" : "stale",
        refresh_token: valid ? action.refresh_token : "",
      };
    }
    function readResult(requestId: string) {
      if (
        !lookup ||
        !registration ||
        requestId !== registration.request_id ||
        (result && result !== "pending") ||
        live.current.states !== states ||
        live.current.version !== version
      )
        return;
      const value =
        readRefresh?.(requestId) ?? (result ? "preview_required" : "pending");
      const status: RefreshStatus =
        typeof value === "string"
          ? {
              request_id: requestId,
              lookup_operation_id: lookup.operation_id,
              operation_id: registration.operation_id,
              edition_id: editionId(lookup.edition_id),
              mbid: lookup.mbid,
              result: value,
              response_saved: value === "preview_required",
              stage: "refresh",
              state: value === "pending" ? "running" : "succeeded",
            }
          : value;
      const outcome =
        status.request_id === requestId &&
        status.lookup_operation_id === lookup.operation_id &&
        status.operation_id === registration.operation_id &&
        status.edition_id === editionId(lookup.edition_id) &&
        status.mbid === lookup.mbid
          ? status.result
          : "stale";
      const verified = authority();
      const current =
        lookup.version === version &&
        live.current.protection.current() &&
        lookup.release_id === identityRelease &&
        lookup.candidate === candidate &&
        verified?.action === lookup.action &&
        verified.action !== "unavailable" &&
        verified.edition_id === lookup.edition_id &&
        verified.mbid === lookup.mbid &&
        verified.revision === lookup.revision;
      const next = outcome !== "pending" && !current ? "stale" : outcome;
      if (next === "preview_required") {
        graphs.current.set(graphKey(lookup), refreshedGraph(lookup.edition_id));
      }
      update({
        lookup: { ...lookup, registration: { ...registration, result: next } },
      });
    }
    const expired = lookup && lookup.version !== version && !sent;
    const disabledDraftCatalog =
      draft && !catalogs.includes(draft.provider) ? draft.provider : undefined;
    const missingChoice = draft?.explicit.some(
      (id) =>
        draft.pairs[id] &&
        !target?.targets.some((row) => row.id === draft.pairs[id]),
    );
    const error =
      state.incompleteGraph === candidate
        ? ru
          ? "Данные издания неполны. Сопоставление недоступно."
          : "Edition data is incomplete. Matching is unavailable."
        : !disabledDraftCatalog && missingChoice
          ? ru
            ? "Назначенный трек исчез. Отмените черновик и выберите издание заново."
            : "An assigned track disappeared. Cancel the draft and select the edition again."
          : lost
            ? ru
              ? "Исчезла сохранённая позиция. Применение заблокировано."
              : "A retained position disappeared. Cannot apply."
            : !disabledDraftCatalog && !editions.length
              ? ru
                ? "Нет включённых каталогов"
                : "No enabled catalogues"
              : !disabledDraftCatalog && candidate && !target
                ? ru
                  ? "Выбранное издание недоступно"
                  : "Selected edition unavailable"
                : conflict
                  ? ru
                    ? "Издание принадлежит другому альбому"
                    : "Edition belongs to another album"
                  : incomplete
                    ? ru
                      ? "Не хватает позиций для всего альбома"
                      : "Too few positions for the whole album"
                    : undefined;
    const score = (track: OriginalTrack, original?: string) =>
      original !== track.id ? 0.21 : track === album.tracks[0] ? 0.42 : 0.94;
    function mapping(draft: Draft | undefined, stale: boolean) {
      const positions =
        draft && target && state.incompleteGraph !== candidate
          ? album.tracks.map((track) => ({
              id: track.id,
              label: label(album, track),
              published: !!track.published,
              selectedTargetId: draft.pairs[track.id],
              canAssignManual:
                !!draft.pairs[track.id] &&
                !draft.explicit.includes(track.id) &&
                samePair(track.id, draft.pairs[track.id]) &&
                assignmentBefore(track) === "automatic",
              needsApproval:
                !!draft.pairs[track.id] &&
                !draft.explicit.includes(track.id) &&
                score(
                  track,
                  target.targets.find(
                    (item) => item.id === draft.pairs[track.id],
                  )?.original,
                ) < threshold,
              choices: target.targets.map((item) => {
                const value = score(track, item.original);
                const weak =
                  value < threshold
                    ? ru
                      ? " · слабая пара"
                      : " · weak pair"
                    : "";
                return {
                  id: item.id,
                  label:
                    item.label + " · " + Math.round(value * 100) + "%" + weak,
                };
              }),
            }))
          : null;
      const protectedMatch =
        !!draft &&
        !!target &&
        album.tracks.some((track) => {
          const after = draft.pairs[track.id];
          return (
            (assignmentBefore(track) === "manual" &&
              !samePair(track.id, after)) ||
            (album.manual &&
              provider === (album.provider ?? "MusicBrainz") &&
              maps.active.edition !== target.key) ||
            track.positionProviderLinks?.some(
              (link) => link.provider === provider && link.id !== after,
            )
          );
        });
      const complete =
        !error &&
        !stale &&
        !!positions?.length &&
        Object.keys(draft?.pairs ?? {}).every((id) =>
          positions.some((p) => p.id === id),
        ) &&
        new Set(positions.map((p) => p.selectedTargetId)).size ===
          positions.length &&
        positions.every((p) =>
          p.choices.some((item) => item.id === p.selectedTargetId),
        );
      const intent: CatalogIntent | undefined =
        complete && draft && target
          ? {
              path: { release_id: album.id },
              provider,
              edition_id: target.key,
              pairs: album.tracks.map(({ id }) => ({
                position_id: id,
                provider_track_id: draft.pairs[id],
                explicit: draft.explicit.includes(id),
              })),
            }
          : undefined;
      return { positions, protectedMatch, intent };
    }
    function catalogRequest(intent: CatalogIntent): CatalogIntent {
      const code = intent.provider.toLowerCase();
      return {
        path: { release_id: identityId("release", intent.path.release_id) },
        provider: code,
        edition_id: identityId(code + "/edition", intent.edition_id),
        pairs: intent.pairs.map((pair) => ({
          explicit: pair.explicit,
          position_id: identityId("position", pair.position_id),
          provider_track_id: identityId(
            code + "/track",
            pair.provider_track_id,
          ),
        })),
      };
    }
    const { positions, protectedMatch, intent } = mapping(
      lookup ? undefined : draft,
      stale,
    );
    const preview = draft?.preview;
    const ready =
      intent &&
      preview?.version === version &&
      JSON.stringify(preview.request) ===
        JSON.stringify(catalogRequest(intent)) &&
      JSON.stringify(preview.intent) === JSON.stringify(intent);
    const savedSearch = state.search;
    const searchGraphChanged =
      savedSearch &&
      savedSearch.catalog !== "Local" &&
      (savedSearch.graphEdition !== activeRefresh?.edition ||
        savedSearch.graphVersion !== activeRefresh?.graphVersion);
    const searchState = searchGraphChanged
      ? {
          catalog: savedSearch.catalog,
          query: savedSearch.query,
          limit: savedSearch.limit,
          version,
        }
      : savedSearch;
    const searchCatalog = searchState?.catalog ?? "";
    const searchCurrent = (catalog = searchCatalog) =>
      !sent &&
      (graphCurrent() || (catalog === "Local" && !!graph?.sameGraph())) &&
      protection.current() &&
      (catalog === "Local" ||
        !catalogs.includes("MusicBrainz") ||
        !activeRefresh ||
        (!activeRefresh.action.disabled && activeRefresh.sameGraph())) &&
      live.current.states === states &&
      live.current.version === version;
    const controls: Omit<ReleaseRematchModel, "onDismiss" | "onConfirm"> = {
      search: catalogSearch(
        locale,
        version,
        catalogs,
        editions,
        searchState,
        (next, selected, refreshId) => {
          if (!searchCurrent(next.catalog)) return;
          const search =
            next.catalog !== "Local"
              ? {
                  ...next,
                  graphEdition: activeRefresh?.edition,
                  graphVersion: activeRefresh?.graphVersion,
                }
              : next;
          const info =
            refreshId && selected ? authority(selected, true) : undefined;
          if (refreshId && !info) {
            update({
              search: { ...search, failed: true },
              selected: undefined,
              lookup: undefined,
            });
            return;
          }
          update({
            search,
            selected,
            lookup:
              refreshId && info && selected
                ? readGrant(info, selected, refreshId, true)
                : undefined,
            incompleteGraph: undefined,
            drafts: draft
              ? {
                  ...state.drafts,
                  [candidate]: { ...draft, preview: undefined, replace: false },
                }
              : state.drafts,
          });
        },
        protection.artists,
        protection.musicBrainzBaseURL,
        protection.readCatalogOperation,
        searchCurrent,
        protection.startCatalog,
        (selected) => {
          const info = authority(selected, false);
          if (
            !info ||
            graphs.current.get(graphKey(info, selected))?.revision ===
              revision ||
            (info.action === "standard" &&
              live.current.standardRefresh?.(album.id, info)?.fresh)
          )
            return;
          return "refresh_required";
        },
      ),
      locale,
      candidate,
      positions,
      stale: !!expired || stale,
      disabledDraftCatalog,
      error,
      editions: editions.map(({ id, edition }) => ({ id, edition })),
      threshold: Math.round(threshold * 100),
      busy: false,
      receipt: matchCommand.receipt,
      refresh:
        !lookup && graph?.action.disabled
          ? {
              editionId: editionId(graph.edition),
              mbid: graph.mbid,
              action: "standard",
              pending: true,
            }
          : lookup && !expired
            ? {
                editionId: editionId(lookup.edition_id),
                mbid: lookup.mbid,
                action: lookup.action,
                receipt:
                  receipt?.status === "unknown"
                    ? {
                        ...receipt,
                        read(id) {
                          if (
                            id !== receipt.id ||
                            live.current.states !== states ||
                            live.current.version !== version
                          )
                            return;
                          receipt.read(id);
                          readResult(id);
                        },
                      }
                    : receipt,
                operation:
                  registration && receipt?.status === "saved"
                    ? {
                        requestId: registration.request_id,
                        lookupOperationId: lookup.operation_id,
                        operationId: registration.operation_id,
                        result,
                        read:
                          !result || result === "pending"
                            ? readResult
                            : undefined,
                      }
                    : undefined,
                pending: sent,
                refreshed,
                retry,
                reason:
                  lookup.phase === "busy"
                    ? ru
                      ? "Обновление занято. Запрос отклонён. После освобождения загрузите издание заново для проверки прав."
                      : "Refresh busy. Request rejected. Reload the edition to recheck permissions once available."
                    : lookup.action === "unavailable"
                      ? ru
                        ? "Нет подтверждённых прав на обновление издания."
                        : "No verified permission to refresh this edition."
                      : result === "incomplete"
                        ? ru
                          ? "Данные издания неполны. Сопоставление недоступно."
                          : "Edition data is incomplete. Matching is unavailable."
                        : result === "stale" || lookup.phase === "stale"
                          ? ru
                            ? "Данные изменились. Загрузите издание заново и проверьте доступное действие."
                            : "Data changed. Reload the edition to check the available action."
                          : retry
                            ? ru
                              ? "Не удалось обновить издание. Повторите загрузку."
                              : "Refresh failed. Reload the edition."
                            : undefined,
                onRefresh:
                  sent ||
                  refreshed ||
                  lookup.phase !== "refresh_required" ||
                  lookup.action === "unavailable"
                    ? undefined
                    : () => {
                        if (
                          !graphCurrent() ||
                          live.current.states !== states ||
                          live.current.version !== version
                        )
                          return;
                        const verified = authority();
                        const expected = verified && {
                          action: verified.action,
                          edition_id: editionId(verified.edition_id),
                          mbid: verified.mbid,
                          refresh_token: lookup.refresh_token,
                        };
                        const action =
                          expected &&
                          (live.current.protection.readRefreshAction?.(
                            identityRelease,
                            lookup.operation_id,
                            { ...expected },
                          ) ??
                            expected);
                        if (
                          !verified ||
                          !action ||
                          action.action !== lookup.action ||
                          action.edition_id !== editionId(lookup.edition_id) ||
                          action.mbid !== lookup.mbid ||
                          action.refresh_token !== lookup.refresh_token ||
                          verified.action === "unavailable" ||
                          lookup.release_id !== identityRelease ||
                          !lookup.operation_id ||
                          !/^[a-f0-9]{64}$/.test(lookup.refresh_token) ||
                          live.current.states[album.id]?.lookup !== lookup ||
                          lookup.candidate !== candidate ||
                          lookup.version !== version ||
                          !live.current.protection.current() ||
                          error ||
                          verified.action !== lookup.action ||
                          verified.edition_id !== lookup.edition_id ||
                          verified.mbid !== lookup.mbid ||
                          verified.revision !== lookup.revision
                        ) {
                          update({
                            lookup: {
                              ...lookup,
                              phase: "stale",
                              refresh_token: "",
                            },
                          });
                          return;
                        }
                        if (verified.revision) {
                          const request = {
                            path: { release_id: identityRelease },
                            request_id: createUUID(),
                            lookup_operation_id: lookup.operation_id,
                            refresh_token: lookup.refresh_token,
                          };
                          // POST /refresh: 409 catalog_match_busy precedes admission.
                          const admission =
                            live.current.protection.startRefresh?.({
                              ...request,
                              path: { ...request.path },
                            }) ?? { operation_id: createUUID() };
                          if ("detail" in admission) {
                            update({
                              lookup: {
                                ...lookup,
                                independent: true,
                                phase: "busy",
                                refresh_token: "",
                              },
                            });
                            return;
                          }
                          const { operation_id } = admission;
                          const saved = refreshCommand.confirm(
                            () => {
                              const grant =
                                live.current.states[album.id]?.lookup;
                              if (
                                grant?.phase !== "refresh_required" ||
                                grant.action !== verified.action ||
                                request.path.release_id !== identityRelease ||
                                request.lookup_operation_id !==
                                  grant.operation_id ||
                                request.refresh_token !== grant.refresh_token ||
                                grant.revision !== verified.revision ||
                                grant.edition_id !== verified.edition_id ||
                                grant.mbid !== verified.mbid
                              )
                                return false;
                              return true;
                            },
                            operation_id,
                            undefined,
                            [],
                            request,
                          );
                          if (saved)
                            update({
                              lookup: {
                                ...lookup,
                                phase: "submitted",
                                registration: {
                                  request_id: request.request_id,
                                  operation_id,
                                },
                              },
                            });
                        }
                      },
              }
            : undefined,
      manual:
        protectedMatch && draft
          ? {
              accepted: !stale && !!draft.replace,
              change(replace) {
                if (ready && !blockers.length) edit({ ...draft, replace });
              },
            }
          : undefined,
      preview:
        ready && preview && target && positions && draft
          ? {
              token: preview.token,
              blockers: preview.blockers.map((item) => ({ ...item })),
              summary: [provider, maps.active.edition, "→", target.key].join(
                " · ",
              ),
              pairs: structuredClone(preview.pairs.map(presentImpact)),
            }
          : null,
      onCandidateChange(selected) {
        if (sent || !graphCurrent()) return;
        update({
          search: undefined,
          lookup: undefined,
          incompleteGraph: undefined,
          selected,
          drafts: draft
            ? {
                ...state.drafts,
                [candidate]: { ...draft, preview: undefined, replace: false },
              }
            : state.drafts,
        });
      },
      onLoad() {
        if (
          !target ||
          error ||
          sent ||
          !graphCurrent() ||
          live.current.states !== states ||
          live.current.version !== version ||
          (lookup && !expired && !refreshed && !retry)
        )
          return;
        const info = authority();
        const found =
          !searchGraphChanged && savedSearch?.version === version && !lookup
            ? savedSearch.lookup
            : undefined;
        if (
          found &&
          (found.provider !== provider.toLowerCase() ||
            found.edition_id !==
              identityId(found.provider + "/edition", target.key) ||
            (info && found.id !== info.mbid))
        )
          return;
        if (info && !live.current.protection.current()) return;
        const independent =
          !!lookup?.independent && result !== "preview_required";
        const loadedGraph = independent
          ? undefined
          : info &&
              (found?.operation_id ||
                (info.action === "standard" &&
                  live.current.standardRefresh?.(album.id, info)?.fresh))
            ? refreshedGraph(info.edition_id)
            : info && graphs.current.get(graphKey(info));
        if (
          info &&
          loadedGraph?.revision === revision &&
          !loadedGraph.complete
        ) {
          update({ lookup: undefined, incompleteGraph: candidate });
          return;
        }
        if (info && loadedGraph?.revision !== revision) {
          update({
            lookup: readGrant(
              info,
              candidate,
              lookup?.phase === "busy" && !expired
                ? lookup.operation_id
                : createUUID(),
              independent,
            ),
            drafts: draft
              ? {
                  ...state.drafts,
                  [candidate]: {
                    ...draft,
                    preview: undefined,
                    replace: false,
                  },
                }
              : state.drafts,
          });
          return;
        }
        const pairs: Mapping = {};
        const explicit = draft?.explicit ?? [];
        const reserved = new Set<string>();
        for (const id of explicit) {
          pairs[id] = draft?.pairs[id] ?? "";
          if (pairs[id]) reserved.add(pairs[id]);
        }
        // Retain manual links before proposing automatic pairs. A deliberate
        // clear remains empty even if an automatic match becomes available.
        if (prior?.edition === target.key) {
          for (const track of album.tracks) {
            const previous = prior.positions[track.id];
            if (
              explicit.includes(track.id) ||
              assignmentBefore(track) !== "manual" ||
              !previous ||
              reserved.has(previous)
            )
              continue;
            pairs[track.id] = previous;
            reserved.add(previous);
          }
        }
        for (const track of album.tracks) {
          if (Object.hasOwn(pairs, track.id)) continue;
          const item = target.targets.find((t) => t.original === track.id);
          if (
            item &&
            !reserved.has(item.id) &&
            score(track, item.original) >= threshold
          ) {
            pairs[track.id] = item.id;
            reserved.add(item.id);
          }
        }
        const freshDraft: Draft = {
          provider,
          retained: album.tracks.map((t) => t.id),
          pairs,
          explicit,
          snapshot: version,
          graphVersion,
        };
        if (result === "preview_required" && !expired) {
          freshDraft.preview = buildPreview(mapping(freshDraft, false));
        }
        update({
          search: undefined,
          lookup: undefined,
          drafts: { ...state.drafts, [candidate]: freshDraft },
        });
      },
      onSelect(id, value) {
        if (
          !draft ||
          stale ||
          !positions?.some(
            (p) =>
              p.id === id &&
              (!value || p.choices.some((item) => item.id === value)),
          )
        )
          return;
        edit({
          ...draft,
          replace: false,
          preview: undefined,
          pairs: { ...draft.pairs, [id]: value },
          explicit: [...new Set([...draft.explicit, id])],
        });
      },
      onPreview() {
        if (!draft || !intent) return;
        const plan = buildPreview({ positions, intent });
        if (plan) edit({ ...draft, replace: false, preview: plan });
      },
    };

    function buildPreview({
      positions,
      intent,
    }: Pick<
      ReturnType<typeof mapping>,
      "positions" | "intent"
    >): Draft["preview"] {
      if (!intent || !target || !positions) return;
      const previous = editions.find(
        (item) =>
          item.edition.provider === provider &&
          item.key === maps.active.edition,
      );
      const pairs: CatalogImpact[] = [];
      for (const {
        position_id: id,
        provider_track_id: after,
        explicit,
      } of intent.pairs) {
        const track = album.tracks.find((row) => row.id === id);
        const row = positions.find((item) => item.id === id);
        const selected = target.targets.find((item) => item.id === after);
        if (!track || !row || !selected) return;
        const before = maps.active.positions[id] ?? null;
        const method = assignmentBefore(track);
        const old = previous?.targets.find((item) => item.id === before);
        const next = row.choices.find((item) => item.id === after);
        const pin = maps.pins[id];
        const current = track.published?.sourceReference;
        const effect = blockers.some((item) => item.position_id === id)
          ? "blocked"
          : track.published
            ? "unchanged"
            : "unpublished";
        const recording = compareRecording(
          track,
          providerRecording(provider, target.key, after, protection.localItems),
          protection.localItems,
        );
        pairs.push({
          position_id: id,
          before,
          after: effect === "blocked" ? null : after,
          assignment_before: method,
          assignment_after:
            effect === "blocked"
              ? null
              : !explicit && samePair(id, after)
                ? method
                : "manual",
          label: [row.label, (old?.label ?? "—") + " → " + next?.label].join(
            " · ",
          ),
          recording_id: identityId("recording", track.libraryRecordingId ?? ""),
          album: maps.album.positions[id] ? describe(maps.album, id) : null,
          pin: pin && describe(pin, id),
          ...pendingProof(id),
          current: current && describe(current.map, id),
          origin_unknown:
            !!track.published && (!current || !!track.published.originUnknown),
          recording_bound: recordingBound(
            track,
            pin ?? maps.album,
            protection.localItems,
          ),
          weak: score(track, selected.original) < threshold,
          needs_approval: row.needsApproval,
          current_recording: recording.currentRecording,
          proposed_recording: recording.proposedRecording,
          comparison: recording.comparison,
          effects: { tags: effect, path: effect, file: effect },
          path: track.published?.path,
        });
      }
      return {
        version,
        token: planToken(),
        intent,
        request: catalogRequest(intent),
        pairs,
        blockers,
      };
    }

    const rematch: ReleaseRematchModel = {
      ...controls,
      onDismiss() {
        if (draft) edit({ ...draft, preview: undefined, replace: false });
      },
      onCancel: () => {
        if (!sent && graphCurrent())
          update({
            selected: undefined,
            search: undefined,
            drafts: undefined,
            lookup: undefined,
            incompleteGraph: undefined,
          });
      },
      onConfirm() {
        const response = rematch.preview;
        if (
          !graphCurrent() ||
          !ready ||
          !preview ||
          !response ||
          response.token !== preview.token ||
          !Array.isArray(response.blockers) ||
          response.blockers.length ||
          preview.blockers.length ||
          blockers.length ||
          !Array.isArray(response.pairs) ||
          response.pairs.length !== album.tracks.length ||
          response.pairs.some((row) => !row?.id) ||
          positions?.some((position) => position.needsApproval) ||
          (protectedMatch && !draft?.replace) ||
          matchCommand.receipt?.status === "unknown" ||
          !draft ||
          !target ||
          live.current.states !== states ||
          live.current.version !== version ||
          !protection.current()
        )
          return;
        const proof = new Map(response.pairs.map((item) => [item.id, item]));
        if (proof.size !== album.tracks.length) return;
        const assignments: Record<string, "automatic" | "manual"> = {};
        let changed = 0;
        let newManual = 0;
        for (const track of album.tracks) {
          const expected = preview.pairs.find(
            (item) => item.position_id === track.id,
          );
          const row = proof.get(track.id);
          const effect = track.published ? "unchanged" : "unpublished";
          if (
            !expected ||
            !row ||
            !row.after ||
            !row.assignmentAfter ||
            row.assignmentBefore !== assignmentBefore(track) ||
            row.after !== draft.pairs[track.id] ||
            row.needsApproval ||
            row.effects?.tags !== effect ||
            row.effects.path !== effect ||
            row.effects.file !== effect ||
            JSON.stringify(row) !== JSON.stringify(presentImpact(expected))
          )
            return;
          assignments[track.id] = row.assignmentAfter;
          if (!samePair(track.id, row.after)) changed++;
          if (
            row.assignmentAfter === "manual" &&
            row.assignmentBefore !== "manual"
          )
            newManual++;
        }
        const command: CatalogConfirmation = {
          ...preview.request,
          token: preview.token,
          request_id: createUUID(),
          accept_manual: protectedMatch && !!draft.replace,
        };
        const confirmed = Object.freeze(
          Object.fromEntries(
            preview.intent.pairs.map((pair) => [
              pair.position_id,
              pair.provider_track_id,
            ]),
          ),
        );
        const updated = {
          ...album,
          tracks: album.tracks.some((track) =>
            track.positionProviderLinks?.some(
              (link) =>
                link.provider === provider && link.id !== confirmed[track.id],
            ),
          )
            ? album.tracks.map((track) => {
                if (
                  !track.positionProviderLinks?.some(
                    (link) =>
                      link.provider === provider &&
                      link.id !== confirmed[track.id],
                  )
                )
                  return track;
                return {
                  ...track,
                  positionProviderLinks: track.positionProviderLinks.map(
                    (link) =>
                      link.provider === provider
                        ? { ...link, id: confirmed[track.id] }
                        : link,
                  ),
                };
              })
            : album.tracks,
          acceptedAlbumMap: maps.album,
          catalogueMatches: {
            ...album.catalogueMatches,
            [provider]: {
              edition: target.key,
              positions: confirmed,
              assignments: Object.freeze(assignments),
            },
          },
        };
        const accepted = matchCommand.confirm(
          () =>
            save(
              releases,
              releases.map((r) => (r.id === album.id ? updated : r)),
            ),
          {
            summary: [provider, album.title, target.edition.catalog].join(
              " · ",
            ),
            changed,
            new_manual: newManual,
          },
          undefined,
          [],
          command,
        );
        if (accepted)
          update({ selected: undefined, drafts: undefined, search: undefined });
        else edit({ ...draft, preview: undefined, replace: false });
      },
    };

    const alternatives = identityChoices(album, ru, protection.localItems);
    const bindingKey = (item: (typeof alternatives)[number]) =>
      JSON.stringify([
        item.track.libraryRecordingId,
        item.provider,
        item.current.id,
      ]);
    const selected = alternatives.find((item) => item.id === state.identity);
    const expected = state.requested;
    const sameIntent = (value: IdentityIntent) =>
      !!expected && JSON.stringify(expected) === JSON.stringify(value);
    const changedIdentity =
      !!state.identity &&
      (!selected ||
        !sameIntent(identityIntent(album.id, selected)) ||
        bindingKey(selected) !== state.originalIdentity ||
        selected.target.id !== state.targetIdentity ||
        !selected.next);
    const affected = releases.flatMap((release) =>
      release.tracks
        .filter(
          (track) =>
            !!selected?.track.libraryRecordingId &&
            track.libraryRecordingId === selected.track.libraryRecordingId,
        )
        .map((track) => ({ release, track })),
    );
    const taken =
      selected?.target &&
      releases.some((r) =>
        r.tracks.some(
          (t) =>
            selected.next && ownsRecording(t, selected.field, selected.next),
        ),
      );
    // Divergent recording edits cannot be resolved by a binding change.
    const guarded =
      new Set(
        affected.map(({ release, track }) =>
          protectedRecording(release, track)
            ? JSON.stringify([
                track.recordingMetadata,
                track.recordingComparisonOverrides,
                track.recordingScalarIntent,
                track.recordingGenreRefs,
                track.recordingCredits,
                track.recordingComposition,
                track.recordingContributors,
                track.recordingArtistCredit,
                track.recordingTitle,
                track.recordingGenres,
              ])
            : "",
        ),
      ).size > 1;
    const checked =
      state.checked?.version === version && state.checked.current()
        ? state.checked
        : undefined;
    const plan = checked?.plan;
    const card =
      state.card?.version === version &&
      !changedIdentity &&
      sameIntent(state.card.intent) &&
      state.card.current()
        ? state.card
        : undefined;
    const waiting = card?.state === "queued" || card?.state === "running";
    const liveSelection = () =>
      !awaitingReceipt &&
      !changedIdentity &&
      protection.current() &&
      live.current.states === states &&
      live.current.version === version;
    const build = (choice: (typeof alternatives)[number]) => {
      const response = identityPlan(
        album.id,
        releases,
        choice,
        catalogs,
        live.current.protection,
        provenMap,
        guarded,
      );
      if (
        !response.positions.some(
          (row) =>
            row.release_id === identityRelease &&
            row.position_id === identityId("position", choice.track.id),
        ) ||
        !releases.some(
          (r) => r.id === album.id && r.tracks.some((t) => !!t.published),
        )
      ) {
        response.blockers.push({
          code: "binding_changed",
          release_id: identityRelease,
          position_id: identityId("position", choice.track.id),
        });
      }
      // One fixture card is cold. Completing its lookup only makes another
      // preview possible; it cannot grant a token or carry approval.
      if (
        choice.next === "alternate/signals/signals-t1" &&
        card?.state !== "succeeded"
      )
        response.blockers.push({
          code: "target_unverified",
          release_id: identityId("release", ""),
          position_id: identityId("position", ""),
        });
      return response;
    };
    const matchesDraft = (response: IdentityPreview) =>
      !!expected &&
      response.release_id === expected.release_id &&
      response.recording_id === expected.recording_id &&
      response.provider === expected.provider &&
      response.current_id === expected.current_id &&
      response.target_id === expected.target_id &&
      response.current.id === expected.current_id &&
      response.target.id === expected.target_id &&
      response.current.namespace === expected.provider &&
      response.target.namespace === expected.provider;
    const allowed =
      !awaitingReceipt &&
      !!selected &&
      !changedIdentity &&
      !taken &&
      !guarded &&
      affected.length > 0 &&
      !!plan?.token &&
      matchesDraft(plan) &&
      /^[0-9a-f]{64}$/.test(plan.token) &&
      plan.complete &&
      !plan.blockers.length;
    const identity: EntityRematchModel = {
      kind: "recording",
      locale,
      busy: false,
      alternatives: alternatives.map(({ id, label }) => ({ id, label })),
      input: state.identity ?? "",
      receipt: identityCommand.receipt,
      intent: expected && { ...expected },
      onLookup:
        expected?.provider === "musicbrainz" &&
        catalogs.includes("MusicBrainz") &&
        !changedIdentity &&
        !awaitingReceipt &&
        plan &&
        matchesDraft(plan) &&
        !plan.token &&
        plan.blockers.length > 0 &&
        plan.blockers.every((b) => b.code === "target_unverified") &&
        card?.state !== "succeeded" &&
        !waiting
          ? () => {
              if (
                !liveSelection() ||
                !checked?.current() ||
                JSON.stringify(identity.intent) !== JSON.stringify(expected) ||
                JSON.stringify(identity.preview) !== JSON.stringify(plan)
              )
                return;
              const { release_id, ...draft } = expected;
              // POST /library/releases/{release_id}/recording-identity/lookup → 202.
              const accepted = protection.startRecordingLookup?.(release_id, {
                ...draft,
                provider: "musicbrainz",
              }) ?? { operation_id: createUUID() };
              update({
                checked: undefined,
                card: {
                  operation_id: accepted.operation_id,
                  intent: expected,
                  current: checked.current,
                  version,
                  state: "queued",
                },
              });
            }
          : undefined,
      operation:
        card && !checked
          ? {
              operation_id: card.operation_id,
              state: card.state,
              read(id) {
                if (
                  !waiting ||
                  id !== card.operation_id ||
                  !liveSelection() ||
                  !card.current()
                )
                  return;
                // GET /operations/{operation_id}. Only the top-level state matters.
                const result = protection.readRecordingOperation?.(id) ?? {
                  state:
                    card.state === "queued"
                      ? ("running" as const)
                      : ("succeeded" as const),
                };
                update({
                  card: { ...card, state: result.state },
                  checked: undefined,
                });
              },
            }
          : undefined,
      preview: plan && structuredClone(plan),
      manual:
        checked && plan?.needs_approval
          ? {
              accepted: checked.accepted,
              change(accepted) {
                if (allowed && checked.current())
                  update({ checked: { ...checked, accepted } });
              },
            }
          : undefined,
      affected:
        selected && checked
          ? affected.map(({ release, track }) => ({
              id: identityId("position", track.id),
              label: [
                release.title,
                release.year,
                release.catalog,
                label(release, track),
              ]
                .filter(Boolean)
                .join(" · "),
            }))
          : undefined,
      error: changedIdentity
        ? ru
          ? "Запись изменилась. Выберите заново."
          : "Recording changed. Select again."
        : taken
          ? ru
            ? "Целевая запись уже занята"
            : "Target recording is owned by another position"
          : guarded
            ? ru
              ? "У записи есть ручные решения или защищённые связи. Перенос заблокирован."
              : "Recording edits or protected links prevent this change."
            : (state.checked && !checked) || (state.card && !card && !checked)
              ? ru
                ? "Данные изменились. Проверьте запись снова."
                : "Data changed. Check the recording again."
              : undefined,
      candidate: selected && allowed ? { label: selected.label } : undefined,
      onChange(id) {
        if (awaitingReceipt) return;
        const item = alternatives.find((row) => row.id === id);
        update({
          identity: id,
          requested: item && identityIntent(album.id, item),
          card: undefined,
          originalIdentity: item && bindingKey(item),
          targetIdentity: item?.target.id,
          checked: undefined,
        });
      },
      onLoad() {
        if (waiting || !selected || !liveSelection()) return;
        const reads = affected.map(({ release }) =>
          standardRefresh?.(release.id),
        );
        const jobs = affected.map(
          ({ release, track }) =>
            !!protection.publicationActive?.(release.id, track.id),
        );
        const next = build(selected);
        if (reads.some((read) => read?.action.disabled)) {
          next.blockers.push({
            code: "target_unverified",
            release_id: identityRelease,
            position_id: identityId("position", selected.track.id),
          });
        }
        if (matchesDraft(next) && next.complete && !next.blockers.length)
          next.token = planToken();
        update({
          card,
          checked: {
            version,
            plan: structuredClone(next),
            accepted: false,
            current: () =>
              reads.every((read) => !read || read.sameGraph()) &&
              affected.every(
                ({ release, track }, i) =>
                  !!live.current.protection.publicationActive?.(
                    release.id,
                    track.id,
                  ) === jobs[i],
              ),
          },
        });
      },
      onDismiss: () => update({ checked: undefined }),
      onCancel: () =>
        update({
          identity: undefined,
          requested: undefined,
          card: undefined,
          originalIdentity: undefined,
          targetIdentity: undefined,
          checked: undefined,
        }),
      onConfirm() {
        if (
          !selected ||
          !allowed ||
          !expected ||
          JSON.stringify(identity.intent) !== JSON.stringify(expected) ||
          !checked?.current() ||
          !plan?.token ||
          !selected.track.libraryRecordingId ||
          (plan.needs_approval && !checked.accepted) ||
          JSON.stringify(identity.preview) !== JSON.stringify(plan) ||
          !protection.current() ||
          live.current.states !== states ||
          live.current.version !== version
        )
          return;
        const fresh = build(selected);
        if (
          JSON.stringify({ ...fresh, token: plan.token }) !==
          JSON.stringify(plan)
        ) {
          update({ checked: undefined });
          return;
        }
        const owners = new Set(affected.map((row) => row.track));
        const next = releases.map((release) => {
          if (!release.tracks.some((track) => owners.has(track)))
            return release;
          return {
            ...release,
            tracks: release.tracks.map((track) =>
              owners.has(track) ? replaceBinding(track, selected) : track,
            ),
          };
        });
        const { release_id, ...draft } = expected;
        const intent = { request_id: createUUID(), ...draft };
        const command: IdentityConfirmation = {
          path: { release_id },
          ...intent,
          token: plan.token,
          accept_manual: plan.needs_approval && checked.accepted,
        };
        const accepted = identityCommand.confirm(
          () => save(releases, next),
          {
            summary: {
              ru: album.title + " · " + selected.receiptLabel.ru,
              en: album.title + " · " + selected.receiptLabel.en,
            },
            identity: {
              ...intent,
              release_id,
              affected_positions: plan.affected_positions,
              affected_releases: plan.affected_releases,
            },
          },
          undefined,
          affected.map(({ release }) => identityId("release", release.id)),
          command,
        );
        if (accepted) identity.onCancel?.();
        else update({ checked: undefined });
      },
    };
    rematch.recording = (id) => {
      const options = alternatives.filter(
        (item) =>
          item.track.libraryRecordingId &&
          identityId("recording", item.track.libraryRecordingId) === id,
      );
      if (!options.length) return;
      const current = options.some((item) => item.id === identity.input);
      return {
        ...identity,
        alternatives: options.map(({ id, label }) => ({ id, label })),
        input: current ? identity.input : "",
        ...(!current
          ? {
              candidate: undefined,
              preview: undefined,
              intent: undefined,
              operation: undefined,
              manual: undefined,
              error: undefined,
              affected: undefined,
              onLookup: undefined,
              onLoad() {},
              onConfirm() {},
              onCancel: undefined,
              onDismiss() {},
            }
          : {}),
        onChange(value) {
          if (options.some((item) => item.id === value) || (!value && current))
            identity.onChange(value);
        },
      };
    };
    return { rematch, identity };
  };
}
