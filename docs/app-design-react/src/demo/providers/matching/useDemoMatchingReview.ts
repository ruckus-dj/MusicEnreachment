import { navigateHash } from "../../../ui/app/hashLocation";
import type { IncomingListGroup } from "../../../ui/features/incoming/IncomingListModel";
import { incomingGroupNames } from "../../../ui/features/incoming/incomingGroupNames";
import {
  type IncomingMatchingRoute,
  incomingGroupMatchingHref,
} from "../../../ui/features/incoming/incomingGroupsRoute";
import { incomingMessages } from "../../../ui/features/incoming/incomingReviewMessages";
import type { ManualSearchSelection } from "../../../ui/features/matching/manualSearchContract";
import { useMatchingWorkspace } from "../../../ui/features/matching/useMatchingWorkspace";
import { fixtureMatchingHistory } from "../../fixtures/fixtureMatchingReview";
import { useDemoMatchingData } from "./useDemoMatchingData";

type DemoMatchingReviewInputs = Parameters<typeof useDemoMatchingData>[0] & {
  route: IncomingMatchingRoute;
  hidden: boolean;
  rows: readonly IncomingListGroup[];
};

/** Add demo history and navigation to the portable matching controller. */
export function useDemoMatchingReview({
  route: { groupId, releaseId, localReleaseId, prepareReleaseId },
  hidden,
  rows,
  ...inputs
}: DemoMatchingReviewInputs) {
  const data = useDemoMatchingData({ ...inputs, groupId });
  const index = rows.findIndex(({ id }) => id === groupId);
  const hrefAt = (offset: number) => {
    const row = rows[index + offset];
    return row ? incomingGroupMatchingHref(row.id) : undefined;
  };
  const createLocalReleaseHref = incomingGroupMatchingHref(groupId, releaseId, {
    localReleaseId,
    prepareReleaseId,
    creatingLocalRelease: true,
  });
  const base = useMatchingWorkspace({
    data: {
      ...data,
      navigation:
        index < 0
          ? undefined
          : {
              previous: hrefAt(-1),
              next: hrefAt(1),
              index: index + 1,
              total: rows.length,
            },
    },
    releaseId,
    localReleaseId,
    prepareReleaseId,
    hidden,
    createLocalReleaseHref,
    onSelect: ({ provider, id }: ManualSearchSelection) =>
      navigateHash(
        provider === "Local"
          ? incomingGroupMatchingHref(groupId, undefined, {
              localReleaseId: id,
            })
          : incomingGroupMatchingHref(groupId, id),
      ),
  });
  if (base.kind !== "workspace") return base;

  const { locale } = data;
  const copy = incomingMessages[locale];
  const names = incomingGroupNames(rows, locale);
  return {
    ...base,
    groupSelect:
      rows.length > 1
        ? {
            label: copy.incomingGroupsLabel,
            value: groupId,
            options: rows.map((row, i) => ({
              value: row.id,
              label: copy.groupOption(
                names[i],
                row.members,
                row.grouping === "manual",
              ),
            })),
            onChange: (id: string) =>
              navigateHash(incomingGroupMatchingHref(id)),
          }
        : undefined,
    automaticHistory: fixtureMatchingHistory(groupId),
  };
}
