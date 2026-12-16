import { useState } from "react";
import type {
  IncomingListModel,
  IncomingRegrouped,
} from "../../../ui/features/incoming/IncomingListModel";
import { incomingMessage } from "../../../ui/features/incoming/incomingOverviewMessages";
import type { IncomingPublicationEdition } from "../../../ui/features/incoming/incomingPublicationModel";
import { readSourceTrackOrder } from "../../../ui/features/matching/sourceFileOrder";
import { useI18n } from "../demoPreferences";
import type { CatalogArtist } from "../library/catalogData";
import { formatUiNotice } from "../notices/uiNotice";
import { demoIncomingComparison } from "./demoIncomingComparison";
import {
  artistName,
  createIncomingState,
  type IncomingFiles,
  type IncomingGroup,
  type IncomingReleases,
  type IncomingState,
  incomingFixtures,
  incomingMatchingCount,
  usableFile,
} from "./incomingModel";
import { incomingOverviewRows } from "./incomingOverview";
import {
  createPublicationWalkthroughReleases,
  incomingPublicationEditions,
} from "./incomingPublicationFixtures";
import { canSplitGroup, splitFileIntoNewGroup } from "./incomingSplitModel";

export type IncomingScreenProps = {
  destination?: import("../publication/publicationOutput").PublicationDestination;
  files?: IncomingFiles;
  releases?: IncomingReleases;
  providers?: IncomingReleases;
  roots?: readonly { path: string }[];
  artists?: CatalogArtist[];
  state?: IncomingState;
  onState?: (state: IncomingState) => void;
  onFiles?: (files: IncomingFiles) => void;
  onReleases?: (releases: IncomingReleases) => void;
  /** Shared publication scheduler owned above the Incoming workspace. */
  publication?: import("../matching/matchingReceiptPublicationQueue").MatchingReceiptPublicationQueuePort;
  publicationEditions?: readonly IncomingPublicationEdition[];
};

const standalonePublicationEditions = incomingPublicationEditions(
  createPublicationWalkthroughReleases(),
);

const publicationDemoCopy = {
  en: {
    badge: "Demo",
    description:
      "Sample publication diagnoses. No audio files are published in this demo.",
    manualReady: "Primary artist selected · ready for manual publication",
  },
  ru: {
    badge: "Демо",
    description:
      "Примеры причин на демо-данных. Макет не публикует аудиофайлы.",
    manualReady: "Основной исполнитель выбран · можно опубликовать вручную",
  },
} as const;

export function useIncomingScreenDemoProvider({
  files: givenFiles,
  roots = [],
  artists = incomingFixtures.artists,
  state: givenState,
  onState,
  publicationEditions = standalonePublicationEditions,
}: IncomingScreenProps): IncomingListModel {
  const { locale } = useI18n();
  const [localState, setLocalState] = useState(createIncomingState);
  const [localFiles] = useState<IncomingFiles>(() =>
    structuredClone(incomingFixtures.files),
  );
  const state = givenState ?? localState;
  const files = givenFiles ?? localFiles;
  const updateState = (next: IncomingState) => {
    givenState ? onState?.(next) : setLocalState(next);
  };
  function moveFile(
    sourceId: string,
    fileId: string,
    targetId: string,
  ): IncomingRegrouped | undefined {
    const source = state.groups.find((group) => group.id === sourceId);
    const target = state.groups.find((group) => group.id === targetId);
    if (!source?.fileIds.includes(fileId) || !target || source === target)
      return;
    const invalidate = (group: IncomingGroup, fileIds: string[]) => ({
      ...group,
      fileIds,
      autoEligible: false,
      processed: false,
      drafts: {},
      reason: { code: "incomplete" as const },
    });
    const remaining = source.fileIds.filter((id) => id !== fileId);
    updateState({
      ...state,
      plan: null,
      groups: state.groups
        .map((group) =>
          group === source
            ? invalidate(group, remaining)
            : group === target
              ? invalidate(group, [...new Set([...group.fileIds, fileId])])
              : group,
        )
        .filter((group) => group.fileIds.length),
    });
    return {
      sourceGroupId: remaining.length ? sourceId : undefined,
      destinationGroupId: targetId,
    };
  }
  function splitFile(
    sourceId: string,
    fileId: string,
  ): IncomingRegrouped | undefined {
    const next = splitFileIntoNewGroup(state, files, sourceId, fileId);
    if (!next) return;
    const destination =
      next.groups[state.groups.findIndex((group) => group.id === sourceId) + 1];
    updateState(next);
    return { sourceGroupId: sourceId, destinationGroupId: destination.id };
  }
  const groups = state.groups;
  const rows = incomingOverviewRows(
    groups,
    files,
    roots.map((root) => root.path),
  );
  const notice =
    state.notice ||
    (state.uiNotice
      ? formatUiNotice(locale, state.uiNotice)
      : state.noticeDescriptor?.code === "automaticPublished"
        ? incomingMessage(
            locale,
            "automaticNotice",
            state.noticeDescriptor.params,
          )
        : state.noticeDescriptor
          ? incomingMessage(locale, "noAutomaticNotice")
          : "");
  return {
    locale,
    refresh: () => updateState(structuredClone(state)),
    notice,
    matchingCount: incomingMatchingCount(groups),
    publication: {
      badge: publicationDemoCopy[locale].badge,
      description: publicationDemoCopy[locale].description,
      editions: publicationEditions.map((edition) =>
        edition.reason.code === "manualReady"
          ? { ...edition, reasonLabel: publicationDemoCopy[locale].manualReady }
          : edition,
      ),
    },
    groups: {
      rows: rows.map(
        ({
          group,
          name,
          memberCount,
          pathCount,
          readyCount,
          paths,
          folderPaths,
        }) => {
          const splitEnabled = canSplitGroup(group, files);
          return {
            id: group.id,
            name,
            artist: artistName(group.artistId, artists),
            evaluation: group.reason,
            members: memberCount,
            paths: pathCount,
            ready: readyCount,
            folderPaths,
            pathEvidence: paths,
            files: group.fileIds.map((id) => {
              const file = files[id];
              const tag = (key: string) => file?.tags?.[key]?.join(" · ");
              return {
                id,
                name: file?.name ?? "",
                path: file?.path,
                ...readSourceTrackOrder(file?.tags),
                trackTag: tag("TRACKNUMBER"),
                title: tag("TITLE"),
                artist: tag("ARTIST") || tag("ALBUMARTIST"),
                album: tag("ALBUM"),
                canMove: true,
                canCreateGroup: splitEnabled && usableFile(file),
              };
            }),
          };
        },
      ),
      move: moveFile,
      comparison: (groupId, names) =>
        demoIncomingComparison({ groupId, groups, files, locale, names }),
      split: splitFile,
    },
  };
}
