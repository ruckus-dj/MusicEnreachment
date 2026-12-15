import { useQueryClient } from "@tanstack/react-query";
import { useMemo, useRef, useState } from "react";
import {
  confirmIncomingGroups,
  getGetIncomingGroupMatchingQueryKey,
  getGetIncomingGroupsQueryKey,
  previewIncomingGroups,
} from "../../api/generated/client";
import type {
  IncomingFileResponse,
  IncomingGroupingActionInput,
  IncomingGroupingEditBody,
  IncomingGroupsBody,
} from "../../api/generated/client.schemas";
import type {
  IncomingGroupName,
  IncomingListGroup,
  IncomingListModel,
  IncomingRegrouped,
} from "../../ui/features/incoming/IncomingListModel";
import type { Locale } from "../../ui/i18n/types";
import {
  incomingSourceFileName,
  readIncomingSourceTrackOrder,
} from "./apiMatchingSources";
import { incomingGroupCountQueryKey } from "./incomingGroupsQueryKeys";
import { incomingOverviewOrder } from "./incomingOverviewOrder";
import {
  incomingComparisonEncoding,
  incomingTagComparisons,
} from "./incomingTagComparison";

function tag(file: IncomingFileResponse | undefined, ...keys: string[]) {
  for (const key of keys) {
    const value = file?.tags?.[key]?.filter(Boolean).join(" · ");
    if (value) return value;
  }
}

function displayTag(file: IncomingFileResponse | undefined, ...keys: string[]) {
  for (const key of keys) {
    const value = (file?.display_tags?.[key] ?? file?.tags?.[key])
      ?.filter(Boolean)
      .join(" · ");
    if (value) return value;
  }
}

function groupContaining(
  snapshot: IncomingGroupsBody,
  memberIds: readonly string[],
) {
  const wanted = new Set(memberIds);
  return snapshot.groups?.find((group) =>
    (group.members ?? []).some((id) => wanted.has(id)),
  );
}

/**
 * Project an API snapshot and keep the preview/confirm/cache workflow mounted
 * even while matching hides the list. The UI consumes accepted group identities.
 */
export function useIncomingGroupsPanel({
  snapshot,
  groupNames,
  locale,
}: {
  snapshot?: IncomingGroupsBody;
  groupNames: ReadonlyMap<string, IncomingGroupName>;
  locale: Locale;
}): IncomingListModel["groups"] {
  const queryClient = useQueryClient();
  const busy = useRef(false);
  const [feedback, setFeedback] =
    useState<NonNullable<IncomingListModel["groups"]>["regrouping"]>();
  const files = useMemo(
    () =>
      new Map((snapshot?.files ?? []).map((file) => [file.variant_id, file])),
    [snapshot?.files],
  );
  const { groups, folderPaths } = useMemo(
    () => incomingOverviewOrder(snapshot?.groups ?? [], files),
    [snapshot?.groups, files],
  );
  const comparison = useMemo(
    () => incomingTagComparisons(groups, files),
    [groups, files],
  );
  const key = getGetIncomingGroupsQueryKey();

  async function previewAndConfirm(actions: IncomingGroupingActionInput[]) {
    if (!snapshot) return { status: "failed" as const };
    const request = {
      epoch: snapshot.epoch,
      base_revision: snapshot.revision,
      actions,
    } satisfies IncomingGroupingEditBody;
    const preview = await previewIncomingGroups(request);
    if (preview.status !== 200 || !preview.data.draft_revision) {
      await queryClient.invalidateQueries({ queryKey: key });
      return {
        status:
          preview.status === 409 ? ("stale" as const) : ("failed" as const),
      };
    }
    const confirmed = await confirmIncomingGroups({
      ...request,
      draft_revision: preview.data.draft_revision,
    });
    if (confirmed.status !== 200) {
      await queryClient.invalidateQueries({ queryKey: key });
      return {
        status:
          confirmed.status === 409 ? ("stale" as const) : ("failed" as const),
      };
    }
    return { status: "ok" as const, snapshot: confirmed.data };
  }

  async function refreshAfterFailure() {
    setFeedback("failed");
    await queryClient.invalidateQueries({ queryKey: key });
  }

  async function regroup(
    actions: IncomingGroupingActionInput[],
    outcome: "moved" | "split",
    from: string,
    member: string,
    remainingMembers: readonly string[],
    target?: string,
  ): Promise<IncomingRegrouped | undefined> {
    busy.current = true;
    setFeedback("moving");
    let invalidations: Promise<unknown> | undefined;
    try {
      const result = await previewAndConfirm(actions);
      if (result.status !== "ok") {
        setFeedback(result.status);
        return;
      }
      await queryClient.cancelQueries({ queryKey: key, exact: true });
      const cached = queryClient.getQueryData<IncomingGroupsBody>(key);
      const accepted =
        cached && cached.epoch > result.snapshot.epoch
          ? cached
          : result.snapshot;
      // Confirm can re-key groups. Use ready members to resolve the new IDs;
      // unready files can retain the previous group's hidden identity.
      const destination = groupContaining(accepted, [member]);
      const remaining = groupContaining(accepted, remainingMembers);
      const remappedGroupIds = new Map([[from, remaining?.id]]);
      if (target !== undefined) remappedGroupIds.set(target, destination?.id);
      if (accepted !== cached) queryClient.setQueryData(key, accepted);
      const matchingIds = [...remappedGroupIds].flatMap(([prior, current]) =>
        current ? [prior, current] : [prior],
      );
      setFeedback(outcome);
      invalidations = Promise.all([
        queryClient.invalidateQueries({
          queryKey: incomingGroupCountQueryKey(),
          exact: true,
        }),
        ...[...new Set(matchingIds)].map((id) =>
          queryClient.invalidateQueries({
            queryKey: getGetIncomingGroupMatchingQueryKey(id),
          }),
        ),
      ]);
      return {
        sourceGroupId: remaining?.id,
        destinationGroupId:
          accepted === result.snapshot ? destination?.id : undefined,
        remappedGroupIds,
      };
    } catch {
      await refreshAfterFailure();
    } finally {
      // Give UI the accepted result promptly, without changing how long
      // invalidation keeps the next edit from starting.
      if (invalidations) {
        void invalidations.catch(refreshAfterFailure).finally(() => {
          busy.current = false;
        });
      } else {
        busy.current = false;
      }
    }
  }

  function move(from: string, member: string, target: string) {
    if (busy.current || from === target) return;
    const source = groups.find((group) => group.id === from);
    if (
      !source?.members?.includes(member) ||
      !groups.some((group) => group.id === target)
    )
      return;
    return regroup(
      [{ kind: "move", member_ids: [member], target_group_id: target }],
      "moved",
      from,
      member,
      source.members.filter((id) => id !== member),
      target,
    );
  }

  function split(from: string, member: string) {
    if (busy.current) return;
    const source = groups.find((group) => group.id === from);
    const ready = source?.members ?? [];
    const unready = new Set(source?.unready_members ?? []);
    if (
      !source ||
      unready.has(member) ||
      !ready.includes(member) ||
      ready.length < 2
    )
      return;
    return regroup(
      [{ kind: "split", group_id: from, member_ids: [member] }],
      "split",
      from,
      member,
      ready.filter((id) => id !== member),
    );
  }

  const rows = useMemo(
    () =>
      groups.map((group): IncomingListGroup => {
        const unready = new Set(group.unready_members ?? []);
        const members = new Set([...(group.members ?? []), ...unready]);
        const readyCount = members.size - unready.size;
        const paths = new Set(
          [...members].flatMap((id) =>
            (files.get(id)?.locations ?? []).map(
              (location) => `${location.root_id}:${location.relative_path}`,
            ),
          ),
        );
        return {
          id: group.id,
          name: groupNames.get(group.id) ?? {},
          grouping: group.manual ? "manual" : "automatic",
          members: members.size,
          paths: paths.size,
          ready: readyCount,
          files: Array.from(members, (id) => {
            const file = files.get(id);
            const path = file?.locations?.[0]?.relative_path;
            return {
              id,
              name: incomingSourceFileName(path) ?? "",
              ...readIncomingSourceTrackOrder(file?.tags),
              trackTag: tag(file, "TRACKNUMBER", "TRACK"),
              title: displayTag(file, "TITLE"),
              path,
              artist: displayTag(file, "ARTIST", "ALBUMARTIST"),
              album: displayTag(file, "ALBUM"),
              canMove: !unready.has(id),
              canCreateGroup: !unready.has(id) && readyCount > 1,
            };
          }),
          folderPaths: folderPaths.get(group.id) ?? [],
        };
      }),
    [files, folderPaths, groups, groupNames],
  );
  if (!snapshot) return undefined;
  return {
    rows,
    move,
    split,
    regrouping: feedback,
    comparison: (groupId, names) => ({
      read: () => comparison(groupId, names, locale),
      encoding: incomingComparisonEncoding(groupId, feedback === "moving"),
    }),
  };
}
