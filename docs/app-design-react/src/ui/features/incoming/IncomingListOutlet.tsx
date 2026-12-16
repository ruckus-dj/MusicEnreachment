import { useEffect, useRef, useState } from "react";
import {
  navigateHash,
  pushHashState,
  replaceHashState,
  useHashLocation,
} from "../../app/hashLocation";
import { focusView } from "../../components/useViewFocus";
import type { Locale } from "../../i18n/types";
import { compareSourceFiles } from "../matching/sourceFileOrder";
import { IncomingGroupsOverviewView } from "./IncomingGroupsOverviewView";
import {
  IncomingGroupsPanel,
  incomingGroupsEmpty,
} from "./IncomingGroupsPanel";
import type {
  IncomingListGroup,
  IncomingListModel,
  IncomingRegroupResult,
} from "./IncomingListModel";
import { IncomingScreenView } from "./IncomingScreenView";
import { incomingGroupNames } from "./incomingGroupNames";
import {
  incomingGroupMatchingHref,
  incomingGroupsListHref,
  incomingListSectionHref,
  readIncomingListLocation,
} from "./incomingGroupsRoute";
import {
  type IncomingMessage,
  incomingMessage,
} from "./incomingOverviewMessages";
import {
  incomingMessages,
  incomingOverviewCopy,
} from "./incomingReviewMessages";

function evaluationText(
  locale: Locale,
  result: IncomingListGroup["evaluation"],
) {
  if (!result || typeof result === "string") return result;
  switch (result.code) {
    case "incomplete":
      return incomingMessage(locale, "incompleteReason");
    case "confident":
      return incomingMessage(locale, "confidentReason", result.params);
    case "compilation":
      return incomingMessage(locale, "compilationReason");
  }
}

function IncomingListGroups({
  groups,
  locale,
  expanded,
}: {
  groups: NonNullable<IncomingListModel["groups"]>;
  locale: Locale;
  expanded: readonly string[];
}) {
  const panel = useRef<HTMLDivElement>(null);
  const disclosures = useRef(new Map<string, HTMLButtonElement>());
  const [pendingFocus, setPendingFocus] = useState<{
    groupId: string;
    destinationGroupId: string;
    fileId: string;
    preventScroll: boolean;
  }>();
  const { rows } = groups;
  useEffect(() => {
    if (!pendingFocus) return;
    const destination = rows.find(
      (row) => row.id === pendingFocus.destinationGroupId,
    );
    // The host may resolve the action before its accepted snapshot renders.
    if (!destination?.files.some((file) => file.id === pendingFocus.fileId))
      return;
    const node = disclosures.current.get(pendingFocus.groupId);
    if (!node) return;
    setPendingFocus(undefined);
    focusView(node, { preventScroll: pendingFocus.preventScroll });
  }, [pendingFocus, rows]);

  async function regroup(
    fileId: string,
    action: () => IncomingRegroupResult,
    restoreFocus: boolean,
  ) {
    const preventScroll = !document.activeElement?.matches(":focus-visible");
    const result = await action();
    if (!result || !panel.current) return;
    const location = readIncomingListLocation(window.location.hash);
    if (!location.isList || location.section !== "matching") return;
    if (result.remappedGroupIds) {
      const remapped = result.remappedGroupIds;
      const ids = location.expanded.flatMap((id) => {
        const replacement = remapped.has(id) ? remapped.get(id) : id;
        return replacement ? [replacement] : [];
      });
      if (
        ids.some((id, index) => id !== location.expanded[index]) ||
        ids.length !== location.expanded.length
      ) {
        replaceHashState(incomingGroupsListHref([...new Set(ids)]));
      }
    }
    if (restoreFocus && result.destinationGroupId) {
      setPendingFocus({
        groupId: result.sourceGroupId ?? result.destinationGroupId,
        destinationGroupId: result.destinationGroupId,
        fileId,
        preventScroll,
      });
    }
  }

  const msg = (key: IncomingMessage, values?: Record<string, string>) =>
    incomingMessage(locale, key, values);
  const collator = new Intl.Collator(locale, {
    numeric: true,
    sensitivity: "base",
  });
  const names = incomingGroupNames(rows, locale);
  const namesById = new Map(rows.map((row, i) => [row.id, names[i]]));
  const destinations = rows.map((row, i) => ({
    id: row.id,
    name: names[i],
    paths: row.folderPaths,
  }));
  const expandedIds = new Set(expanded);
  return (
    <div ref={panel}>
      <IncomingGroupsPanel
        locale={locale}
        count={rows.length}
        status={
          groups.regrouping
            ? incomingOverviewCopy[locale][groups.regrouping]
            : undefined
        }
      >
        <IncomingGroupsOverviewView
          locale={locale}
          labels={{
            caption: msg("overviewCaption"),
            group: msg("group"),
            filesPaths: msg("uniqueFilesPaths"),
            ready: msg("readyTotal"),
            status: msg("evaluationState"),
            empty: incomingGroupsEmpty(locale),
            number: msg("columnNumber"),
            title: msg("columnTitle"),
            artist: msg("columnArtist"),
            album: msg("columnAlbum"),
            actions: msg("columnActions"),
            noTitle: msg("missingFileTitle"),
            noValue: msg("noValue"),
            expand: (name) => msg("filesIn", { name }),
            openGroup: (name) => msg("openGroup", { name }),
            openGroupAction: msg("openGroupAction"),
          }}
          rows={rows.map((row, i) => {
            const opened = expandedIds.has(row.id);
            return {
              id: row.id,
              name: names[i],
              secondary:
                row.grouping === "manual"
                  ? incomingMessages[locale].manualGrouping
                  : row.grouping === "automatic"
                    ? incomingMessages[locale].automaticGrouping
                    : row.artist || msg("artistNotSpecified"),
              status: evaluationText(locale, row.evaluation),
              members: row.members,
              paths: row.paths,
              ready: row.ready,
              matchingHref: incomingGroupMatchingHref(row.id),
              opened,
              comparison: opened
                ? groups.comparison?.(row.id, namesById)
                : undefined,
              files: opened
                ? [...row.files]
                    .sort((a, b) => compareSourceFiles(a, b, "track", collator))
                    .map((file) => ({
                      ...file,
                      trackNumber: file.trackNumber ?? file.trackTag,
                      title: file.title || msg("missingFileTitle"),
                      artist: file.artist || msg("noValue"),
                      album: file.album || msg("noValue"),
                      canMove: file.canMove && destinations.length > 1,
                    }))
                : [],
              pathEvidence: opened
                ? row.pathEvidence?.map(({ key, root, path }) => ({
                    key,
                    label: root ? `${root} / ${path}` : path,
                  }))
                : undefined,
              destinations: opened
                ? destinations.filter(({ id }) => id !== row.id)
                : [],
            };
          })}
          disabled={groups.regrouping === "moving"}
          onToggle={(id) =>
            navigateHash(
              incomingGroupsListHref(
                expandedIds.has(id)
                  ? expanded.filter((openId) => openId !== id)
                  : [...expanded, id],
              ),
            )
          }
          onMove={(id, fileId, target, focus) =>
            void regroup(fileId, () => groups.move(id, fileId, target), focus)
          }
          onSplit={(id, fileId) =>
            void regroup(fileId, () => groups.split(id, fileId), true)
          }
          disclosureRef={(id, node) => {
            if (node) disclosures.current.set(id, node);
            else disclosures.current.delete(id);
          }}
        />
      </IncomingGroupsPanel>
    </div>
  );
}

export function IncomingListOutlet({ model }: { model: IncomingListModel }) {
  const hash = useHashLocation();
  const { expanded, section, publicationStatus } =
    readIncomingListLocation(hash);
  const copy = incomingMessages[model.locale];
  return (
    <IncomingScreenView
      locale={model.locale}
      hidden={model.hidden}
      headingAction={{ label: copy.refreshGroups, onPress: model.refresh }}
      loading={model.loading ? copy.loadingGroups : undefined}
      error={model.error}
      notice={model.notice}
      showProcessingStages={model.showProcessingStages}
      matchingCount={model.matchingCount}
      publication={
        model.publication
          ? { ...model.publication, initialStatus: publicationStatus }
          : undefined
      }
      selectedSection={section}
      onSectionChange={(section) =>
        pushHashState(incomingListSectionHref(hash, section))
      }
      panel={
        model.groups ? (
          <IncomingListGroups
            key={model.hidden ? "hidden" : "visible"}
            locale={model.locale}
            groups={model.groups}
            expanded={model.hidden ? [] : expanded}
          />
        ) : undefined
      }
    />
  );
}
