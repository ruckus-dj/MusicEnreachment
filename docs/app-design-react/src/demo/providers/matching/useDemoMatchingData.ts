import { useRef, useState } from "react";
import type {
  MatchingBoardData,
  MatchingTarget,
  MatchingWorkspaceData,
} from "../../../ui/features/matching/matchingWorkspaceData";
import { matchingMessage } from "../../../ui/features/matching/matchingWorkspaceMessages";
import { sourceLocationHref } from "../../../ui/features/sources/sourcesRoute";
import {
  fixtureMatchingBoard,
  fixtureMatchingSources,
} from "../../fixtures/fixtureMatchingBoard";
import { fixtureMatchingProbe } from "../../fixtures/fixtureMatchingReview";
import { useI18n } from "../demoPreferences";
import {
  assignFile,
  createIncomingState,
  findTarget,
  getDraft,
  type IncomingFiles,
  type IncomingGroup,
  type IncomingPlan,
  type IncomingReleases,
  type IncomingState,
  incomingFixtures,
  type MatchingLinkReceipt,
  matchingDraftKey,
  providerReleases,
  sourceIds,
  unassignFile,
  usableFile,
} from "../incoming/incomingModel";
import {
  type CatalogArtist,
  type OriginalRelease,
  sameEdition,
} from "../library/catalogData";
import type { PublicationDestination } from "../publication/publicationOutput";
import { prepareDemoMatchingEdition } from "./matchingEditionPreparation";
import {
  projectEditions,
  projectionKey,
  searchDemoMatchingEditions,
} from "./matchingEditionSearch";
import { saveMatchingLinks } from "./matchingLinks";
import { readDemoReceiptPublication } from "./matchingReceiptPublicationData";
import type { MatchingReceiptPublicationQueuePort } from "./matchingReceiptPublicationQueue";
import {
  DEFAULT_MATCHING_PAGE_SIZE,
  matchingArtistCredit,
} from "./matchingSearch";
import { useDemoReceiptPublicationData } from "./useDemoReceiptPublicationData";

const orbitPairScores: Readonly<Record<string, number>> = {
  "north-f5": 58,
  "north-f8": 66,
};

type DemoMatchingInputs = {
  matchingPolicy?: { catalogs: readonly string[]; threshold: number };
  musicBrainzBaseURL?: string;
  destination?: PublicationDestination;
  files?: IncomingFiles;
  releases?: IncomingReleases;
  providers?: IncomingReleases;
  artists?: CatalogArtist[];
  state?: IncomingState;
  onState?: (state: IncomingState) => void;
  onReleases?: (releases: IncomingReleases) => void;
  publication?: MatchingReceiptPublicationQueuePort;
};

function describeTarget(
  release: OriginalRelease,
  mode: MatchingTarget["mode"],
  artists: CatalogArtist[],
): MatchingTarget {
  return {
    id: release.id,
    provider: release.provider ?? "MusicBrainz",
    mode,
    hasTrackList: release.tracks.length > 0,
    detail: [
      matchingArtistCredit(release, artists),
      release.provider ?? "MusicBrainz",
      release.year,
      release.country,
      release.catalog,
    ],
  };
}

function receiptMatchesTarget(
  receipt: MatchingLinkReceipt,
  target: OriginalRelease,
  releases: IncomingReleases,
) {
  return releases.some(
    (saved) => saved.id === receipt.releaseId && sameEdition(saved, target),
  );
}

export function useDemoMatchingData({
  groupId,
  destination,
  files = incomingFixtures.files,
  releases: givenReleases,
  providers: supplied = providerReleases,
  matchingPolicy,
  musicBrainzBaseURL = "https://musicbrainz.org",
  artists = incomingFixtures.artists,
  state: givenState,
  onState,
  onReleases,
  publication,
}: DemoMatchingInputs & { groupId?: string }): MatchingWorkspaceData {
  const { locale } = useI18n();
  const catalogs = matchingPolicy?.catalogs ?? [
    ...new Set(supplied.map((item) => item.provider ?? "MusicBrainz")),
  ];
  const threshold = matchingPolicy?.threshold ?? 70;
  const providers = projectEditions(supplied, catalogs.includes("Orbit"));
  const orbitFailed = useRef(false);
  const [orbitRevision, setOrbitRevision] = useState(0);
  const [localState, setLocalState] = useState(createIncomingState);
  const [localReleases, setLocalReleases] = useState<IncomingReleases>(() =>
    structuredClone(incomingFixtures.releases),
  );
  const state = givenState ?? localState;
  const releases = givenReleases ?? localReleases;
  const activeGroupId = groupId ?? state.groupId;
  const group = state.groups.find((item) => item.id === activeGroupId);
  const storedTarget = group ? findTarget(group, releases, providers) : null;
  const searchableEditions = providers.filter(
    (release) =>
      catalogs.includes(release.provider ?? "MusicBrainz") &&
      release.tracks.length > 0,
  );
  const resolveTarget = ({ id, mode, provider }: MatchingTarget) =>
    providers.find(
      (release) =>
        release.id === id &&
        (release.provider ?? "MusicBrainz") === provider &&
        (mode === "local") === (release.provider === "Local"),
    ) ??
    (storedTarget?.id === id &&
    (storedTarget.provider ?? "MusicBrainz") === provider &&
    group?.mode === mode
      ? storedTarget
      : undefined);
  const draftGroup = (
    source: IncomingGroup,
    target: MatchingTarget,
  ): IncomingGroup => ({
    ...source,
    mode: target.mode,
    drafts: structuredClone(source.drafts),
  });

  // Both the board and the save projection start from the same scored pairs.
  function reviewDraft(
    source: IncomingGroup,
    target: MatchingTarget,
    release: OriginalRelease,
  ) {
    const draft = draftGroup(source, target);
    // A split deliberately starts with an empty draft for the current edition.
    // Only seed new drafts. Existing assignments include explicit user choices.
    const existing = Object.hasOwn(
      source.drafts,
      matchingDraftKey(target.mode, release.id),
    );
    const assignments = getDraft(draft, files, providers, releases, release);
    const pairs = source.fileIds.flatMap((sourceId) => {
      const file = files[sourceId];
      if (
        !file?.providerTrackId ||
        !usableFile(file) ||
        target.mode === "local"
      )
        return [];
      // File evidence refers to MusicBrainz. Only the synthetic Orbit edition
      // has an independent set of corresponding source/position pairs.
      const orbitPosition = /^north-f([1-8])$/.exec(sourceId)?.[1];
      const trackId =
        target.provider === "MusicBrainz"
          ? projectionKey(target.provider, file.providerTrackId)
          : target.provider === "Orbit" &&
              release.providerId === "p-north" &&
              orbitPosition
            ? projectionKey(target.provider, "p-north-t" + orbitPosition)
            : undefined;
      if (!trackId) return [];
      if (!release.tracks.some((track) => track.id === trackId)) return [];
      // Illustrative pair evidence for the two editions, independent of album eligibility.
      const score =
        file.confidence === "high"
          ? target.provider === "Orbit"
            ? (orbitPairScores[sourceId] ?? 91)
            : 97
          : 43;
      if (existing) return [{ sourceId, trackId, score }];
      if (score < threshold) unassignFile(assignments, trackId, sourceId);
      else if (!sourceIds(assignments[trackId]).includes(sourceId)) {
        assignFile(
          draft,
          trackId,
          sourceId,
          files,
          releases,
          providers,
          release,
        );
      }
      return [{ sourceId, trackId, score }];
    });
    return { draft, assignments, pairs };
  }

  const revision = JSON.stringify([
    state.inventoryVersion,
    threshold,
    catalogs,
    orbitRevision,
    group?.fileIds.map((id) => [id, files[id]?.sha256, usableFile(files[id])]),
  ]);
  return {
    locale,
    catalogs,
    revision,
    initialSearchLimit: DEFAULT_MATCHING_PAGE_SIZE,
    group: group
      ? {
          id: group.id,
          title: group.title,
          sourcePath: `/mnt/inbox/${group.id}`,
          compilation: group.compilation,
          sources: fixtureMatchingSources(group.fileIds, files).map(
            (source) => {
              const file = files[source.id];
              const probe = fixtureMatchingProbe(file);
              const location = file?.locations?.[0];
              const stream = probe?.streams[0];
              return {
                ...source,
                tags: file?.tags,
                rawTags: file?.tags,
                format: probe?.container.longName ?? file?.codec,
                sampleRateHz: stream?.sampleRateHz,
                bitsPerSample: stream?.bitsPerSample,
                channels: stream?.channels,
                sizeBytes: location?.size,
                analysisHref:
                  probe && location
                    ? sourceLocationHref(location.rootId, location.id)
                    : undefined,
              };
            },
          ),
          defaultTarget:
            storedTarget &&
            (group.mode === "local" || !group.reviewBeforeSelection)
              ? describeTarget(storedTarget, group.mode, artists)
              : null,
        }
      : null,
    targets: providers.map((release) =>
      describeTarget(
        release,
        release.provider === "Local" ? "local" : "provider",
        artists,
      ),
    ),
    async search(request) {
      const unavailable =
        request.catalog === "Orbit" &&
        catalogs.includes("Orbit") &&
        !orbitFailed.current;
      if (unavailable) orbitFailed.current = true;
      await new Promise((resolve) => setTimeout(resolve, 300));
      return searchDemoMatchingEditions(
        request,
        searchableEditions,
        artists,
        musicBrainzBaseURL,
        unavailable ? ["Orbit"] : [],
      );
    },
    preparationEnabled: catalogs.includes("MusicBrainz"),
    prepare: (request) =>
      prepareDemoMatchingEdition(
        request,
        searchableEditions,
        musicBrainzBaseURL,
      ),
    describePositions(target, localReleaseId) {
      return localReleaseId || target?.mode === "local"
        ? {
            hint: matchingMessage(locale, "localTrackListHint"),
            orderLabel: matchingMessage(locale, "localOrder"),
          }
        : { hint: matchingMessage(locale, "providerTrackListHint") };
    },
    readBoard(target): MatchingBoardData | null {
      const release = resolveTarget(target);
      if (!group || !release) return null;
      const { assignments, pairs } = reviewDraft(group, target, release);
      const board = fixtureMatchingBoard(
        group.id,
        group.fileIds,
        release,
        files,
        assignments,
        (id) => artists.find((artist) => artist.id === id)?.name,
      );
      return {
        release: board.release,
        review:
          target.mode === "local"
            ? undefined
            : {
                threshold,
                pairs,
                reason:
                  target.provider === "Orbit" && orbitRevision
                    ? "changed"
                    : group.id === "north"
                      ? "unconfirmed"
                      : undefined,
              },
        associations: board.associations,
        positionLabels: Object.fromEntries(
          release.tracks.map((track) => [
            track.id,
            `${track.displayedNumber ?? track.position} · ${track.title}`,
          ]),
        ),
      };
    },
    readReceipt(target) {
      if (target === null) return undefined;
      const release = target ? resolveTarget(target) : undefined;
      const receipt = state.receipts
        .filter(
          (item) =>
            item.groupId === activeGroupId &&
            (!target ||
              (release && receiptMatchesTarget(item, release, releases))),
        )
        .at(-1);
      if (!receipt) return undefined;
      const publicationData = readDemoReceiptPublication({
        locale,
        receipt,
        releases,
        files,
        artists,
        savedReceipts: state.receipts,
        destination,
        publication,
      });
      return {
        id: receipt.id,
        groupTitle: receipt.groupTitle,
        releaseTitle: receipt.releaseTitle,
        links: receipt.positions.flatMap((position) =>
          position.sourceIds.map((id) => ({
            key: `${position.trackId}:${id}`,
            source: files[id]?.name ?? id,
            positionId: position.trackId,
            position: `${position.displayedNumber ?? position.position} · ${position.title}`,
          })),
        ),
        remaining: receipt.remainingFileIds.map((id, index) => ({
          key: id,
          name: receipt.remainingFileNames[index] ?? id,
        })),
        publication: {
          key: receipt.id,
          positions: publicationData.positions,
          useData(request) {
            return useDemoReceiptPublicationData(
              publicationData,
              locale,
              request,
            );
          },
        },
      };
    },
    saveLinks({
      groupId,
      target,
      revision: expected,
      trackIds,
      edits,
      associations,
    }) {
      const release = resolveTarget(target);
      if (
        group?.id !== groupId ||
        !release ||
        expected !== revision ||
        release.tracks.length !== trackIds.length ||
        release.tracks.some((track, index) => track.id !== trackIds[index])
      )
        return undefined;
      if (target.provider === "Orbit" && !orbitRevision) {
        setOrbitRevision(1);
        return undefined;
      }
      const exact = releases.filter((item) => sameEdition(item, release));
      if (exact.length > 1) return undefined;
      const existing = exact[0];
      if (target.mode === "local") {
        const current = providers.some(
          (item) =>
            item.provider === "Local" &&
            item.id === release.id &&
            item.providerId === release.providerId,
        );
        if (!release.providerId || !current) return undefined;
      }

      const { draft: editGroup, assignments } = reviewDraft(
        group,
        target,
        release,
      );
      for (const { action, trackId, sourceId } of edits) {
        if (action === "add")
          assignFile(
            editGroup,
            trackId,
            sourceId,
            files,
            releases,
            providers,
            release,
          );
        else unassignFile(assignments, trackId, sourceId);
      }
      const currentMembers = new Set(group.fileIds);
      for (const trackId of trackIds) {
        const reviewed = new Set(associations[trackId] ?? []);
        const projected = sourceIds(assignments[trackId]);
        for (const id of reviewed) {
          if (
            currentMembers.has(id) &&
            usableFile(files[id]) &&
            !projected.includes(id)
          )
            return undefined;
        }
        for (const id of projected) {
          if (!reviewed.has(id)) unassignFile(assignments, trackId, id);
        }
      }
      const plan: IncomingPlan = {
        groupId: group.id,
        mode: target.mode,
        target: release,
        localReleaseId: existing?.id ?? null,
        assignments,
        inventoryVersion: state.inventoryVersion,
      };
      const nextState = structuredClone(state);
      const nextGroup = nextState.groups.find((item) => item.id === group.id);
      if (!nextGroup) return undefined;
      const nextReleases = structuredClone(releases);
      const result = saveMatchingLinks(
        plan,
        nextGroup,
        nextState,
        files,
        nextReleases,
        providers,
      );
      if (!result) return undefined;
      if (givenReleases) onReleases?.(nextReleases);
      else setLocalReleases(nextReleases);
      if (givenState) onState?.(nextState);
      else setLocalState(nextState);
      return { receiptId: result.receipt.id };
    },
  };
}
