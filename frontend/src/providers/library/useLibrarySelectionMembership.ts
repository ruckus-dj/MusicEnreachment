import { useQuery } from "@tanstack/react-query";
import { resolveLibrarySelection } from "../../api/generated/client";
import type {
  LibrarySelectionMember,
  LibrarySelectionMembership,
} from "../../ui/features/library/LibrarySelectionWorkspace";

/** Resolve only the parents on the ready page; never infer membership from counts. */
export function useLibrarySelectionMembership({
  artistIDs = [],
  releaseIDs = [],
  trackPositions,
  pageReady,
}: {
  artistIDs?: string[];
  releaseIDs?: string[];
  trackPositions?: LibrarySelectionMember[];
  pageReady: boolean;
}): LibrarySelectionMembership {
  const hasParents = artistIDs.length + releaseIDs.length > 0;
  const membership = useQuery({
    queryKey: ["library-selection-membership", artistIDs, releaseIDs],
    enabled: pageReady && hasParents,
    retry: false,
    queryFn: async ({ signal }) => {
      const response = await resolveLibrarySelection(
        { artist_ids: artistIDs, release_ids: releaseIDs },
        { signal },
      );
      if (response.status !== 200) {
        throw new Error(String(response.status));
      }
      return response.data.positions;
    },
  });
  if (!pageReady) return { kind: "pending" };
  if (hasParents && membership.isError) {
    return {
      kind: "failure",
      reason: membership.error.message === "409" ? "too-large" : "unavailable",
      retry: () => void membership.refetch(),
    };
  }
  if (hasParents && !membership.data) return { kind: "pending" };
  return { kind: "ready", positions: trackPositions ?? membership.data ?? [] };
}
