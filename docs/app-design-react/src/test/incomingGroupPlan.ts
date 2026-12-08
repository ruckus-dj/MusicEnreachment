import {
  findTarget,
  getDraft,
  type IncomingFiles,
  type IncomingPlan,
  type IncomingReleases,
  type IncomingState,
  providerReleases,
} from "../demo/providers/incoming/incomingModel";

/** Snapshot an incoming group for tests that exercise an already prepared plan. */
export function incomingGroupPlan(
  state: IncomingState,
  files: IncomingFiles,
  releases: IncomingReleases,
  groupId = state.groupId,
): IncomingPlan {
  const group = state.groups.find((item) => item.id === groupId);
  if (!group) throw new Error(`Missing incoming fixture group ${groupId}`);
  const target = findTarget(group, releases, providerReleases);
  if (!target) throw new Error(`Missing target for fixture group ${groupId}`);
  const local =
    group.mode === "local"
      ? target
      : releases.find(
          (release) => release.providerId === (target.providerId ?? target.id),
        );
  return {
    mode: group.mode,
    groupId,
    target: structuredClone(target),
    localReleaseId: local?.id ?? null,
    assignments: structuredClone(
      getDraft(group, files, providerReleases, releases),
    ),
    inventoryVersion: state.inventoryVersion,
  };
}
