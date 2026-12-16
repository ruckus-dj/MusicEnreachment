import { useState } from "react";
import type {
  MatchingBoardData,
  MatchingTarget,
  MatchingWorkspaceData,
} from "../../../ui/features/matching/matchingWorkspaceData";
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
  providerReleases,
  sourceIds,
  unassignFile,
  usableFile,
} from "../incoming/incomingModel";
import type { CatalogArtist, OriginalRelease } from "../library/catalogData";
import type { PublicationDestination } from "../publication/publicationOutput";
import { prepareDemoMatchingEdition } from "./matchingEditionPreparation";
import { searchDemoMatchingEditions } from "./matchingEditionSearch";
import { saveMatchingLinks } from "./matchingLinks";
import { readDemoReceiptPublication } from "./matchingReceiptPublicationData";
import type { MatchingReceiptPublicationQueuePort } from "./matchingReceiptPublicationQueue";
import {
  DEFAULT_MATCHING_PAGE_SIZE,
  matchingArtistCredit,
} from "./matchingSearch";
import { useDemoReceiptPublicationData } from "./useDemoReceiptPublicationData";

type DemoMatchingInputs = {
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
  mode: MatchingTarget["mode"],
) {
  const id = String(target.id);
  if (mode === "local") {
    return (
      target.providerId != null &&
      receipt.providerReleaseId === target.providerId
    );
  }
  return (
    receipt.releaseId === id ||
    receipt.providerReleaseId === id ||
    (target.providerId != null &&
      receipt.providerReleaseId === target.providerId) ||
    receipt.releaseId === `import-${id}`
  );
}

function exactLocalRelease(
  target: OriginalRelease,
  releases: IncomingReleases,
) {
  return target.providerId
    ? releases.filter(
        (release) =>
          release.provider === "Local" &&
          release.providerId === target.providerId,
      )
    : [];
}

export function useDemoMatchingData({
  groupId,
  destination,
  files = incomingFixtures.files,
  releases: givenReleases,
  providers = providerReleases,
  artists = incomingFixtures.artists,
  state: givenState,
  onState,
  onReleases,
  publication,
}: DemoMatchingInputs & { groupId?: string }): MatchingWorkspaceData {
  const { locale } = useI18n();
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
    (release) => release.provider !== "Local" || release.tracks.length > 0,
  );
  const resolveTarget = ({ id, mode }: MatchingTarget) =>
    providers.find(
      (release) =>
        release.id === id &&
        (mode === "local") === (release.provider === "Local"),
    ) ??
    (storedTarget?.id === id && group?.mode === mode
      ? storedTarget
      : undefined);
  const draftGroup = (
    source: IncomingGroup,
    target: MatchingTarget,
  ): IncomingGroup => ({
    ...source,
    mode: target.mode,
    drafts: { ...source.drafts },
  });

  return {
    locale,
    revision: state.inventoryVersion,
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
    search: (request) =>
      searchDemoMatchingEditions(request, searchableEditions, artists),
    prepare: (request) => prepareDemoMatchingEdition(request, providers),
    readBoard(target): MatchingBoardData | null {
      const release = resolveTarget(target);
      if (!group || !release) return null;
      const assignments = getDraft(
        draftGroup(group, target),
        files,
        providers,
        releases,
        release,
      );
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
              (release && receiptMatchesTarget(item, release, target.mode))),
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
    saveLinks({ groupId, target, revision, trackIds, edits, associations }) {
      const release = resolveTarget(target);
      if (
        group?.id !== groupId ||
        !release ||
        revision !== state.inventoryVersion ||
        release.tracks.length !== trackIds.length ||
        release.tracks.some((track, index) => track.id !== trackIds[index])
      )
        return undefined;
      let existing: OriginalRelease | undefined;
      if (target.mode === "local") {
        const current = providers.some(
          (item) =>
            item.provider === "Local" &&
            item.id === release.id &&
            item.providerId === release.providerId,
        );
        if (!release.providerId || !current) return undefined;
        const exact = exactLocalRelease(release, releases);
        if (exact.length > 1) return undefined;
        existing = exact[0];
      } else {
        existing = releases.find(
          (item) =>
            item.providerId === release.id ||
            item.providerId === release.providerId,
        );
      }

      const editGroup = draftGroup(group, target);
      editGroup.drafts = structuredClone(editGroup.drafts);
      const assignments = getDraft(
        editGroup,
        files,
        providers,
        releases,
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
