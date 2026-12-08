import { useEffect, useState } from "react";
import {
  getLibraryPositionTagComparison,
  getSourceLocation,
} from "../../api/generated/client";
import type {
  LibrarySourceLocationResponse,
  LibraryTagComparisonResponse,
  LibraryTrackSourceResponse,
  SourceMetadataResponse,
} from "../../api/generated/client.schemas";
import type { LibraryPositionSourceInspectionModel } from "../../ui/features/library/LibraryPositionSourceTagsDrawer";
import type {
  LibraryPositionTagEvidenceComparisonState,
  LibraryPositionTagEvidenceCurrentState,
  LibraryPositionTagEvidenceLocation,
  LibraryPositionTagEvidenceModel,
  LibraryPositionTagEvidenceSourceState,
} from "../../ui/features/library/LibraryPositionTagEvidenceView";

type Tags = Readonly<Record<string, readonly string[] | null>>;
type ReadOutcome =
  | { state: "failed" | "missing" }
  | { state: "saved"; metadata: SourceMetadataResponse };
type CurrentTags =
  | { state: "loading" | "absent" | "unavailable" }
  | { state: "saved"; tags: Tags };

type PositionEvidence =
  | { state: "loading" | "unavailable" }
  | { state: "saved"; data: LibraryTagComparisonResponse };

function useSourceTags(
  variantId: string | undefined,
  location: LibrarySourceLocationResponse | undefined,
) {
  const rootId = location?.root_id;
  const readLocationId = location?.location_id;
  const key = JSON.stringify([
    variantId,
    rootId,
    readLocationId,
    location?.mtime,
  ]);
  const [stored, setRead] = useState<{
    key: string;
    retry: number;
    result?: ReadOutcome;
  }>({ key, retry: 0 });
  const scope = stored.key === key ? stored : { key, retry: 0 };
  if (scope !== stored) setRead(scope);
  const { retry, result } = scope;
  useEffect(() => {
    if (!rootId || !readLocationId || !variantId) return;
    const controller = new AbortController();
    const finish = (result: ReadOutcome) => {
      if (controller.signal.aborted) return;
      setRead((current) =>
        current.key === key && current.retry === retry
          ? { ...current, result }
          : current,
      );
    };
    void getSourceLocation(rootId, readLocationId, {
      signal: controller.signal,
      cache: "no-store",
    })
      .then((response) => {
        if (controller.signal.aborted) return;
        if (
          response.status !== 200 ||
          response.data.root_id !== rootId ||
          response.data.location_id !== readLocationId ||
          (response.data.media_variant_id &&
            response.data.media_variant_id !== variantId)
        ) {
          finish({ state: "failed" });
          return;
        }
        const metadata = response.data.steps?.find(
          (step) => step.name === "metadata",
        )?.metadata;
        finish(
          metadata && response.data.media_variant_id === variantId
            ? { state: "saved", metadata }
            : { state: "missing" },
        );
      })
      .catch(() => finish({ state: "failed" }));
    return () => controller.abort();
  }, [rootId, readLocationId, variantId, key, retry]);

  const source: LibraryPositionTagEvidenceSourceState | undefined = !location
    ? undefined
    : result?.state === "saved"
      ? {
          state: "saved",
          tags: result.metadata.tags,
          reader: result.metadata.provenance,
        }
      : { state: result?.state ?? "loading" };
  return {
    source,
    onRetry: () =>
      setRead((current) => ({ key: current.key, retry: current.retry + 1 })),
  };
}

type LibraryPositionTagEvidenceModelProps = {
  releaseId: string;
  positionId: string;
  refreshToken?: string;
  source?: Pick<LibraryTrackSourceResponse, "media_variant_id" | "locations">;
  current: CurrentTags;
  primaryRead?: {
    location: LibrarySourceLocationResponse;
    snapshot: ReturnType<typeof useSourceTags>;
  };
};

export function useLibraryPositionSourceInspection(
  {
    sources,
    ...proof
  }: Omit<LibraryPositionTagEvidenceModelProps, "source" | "primaryRead"> & {
    sources: readonly LibraryTrackSourceResponse[];
  },
  variantId: string,
): LibraryPositionSourceInspectionModel {
  const source = sources.find((item) => item.media_variant_id === variantId);
  const location = source?.locations?.[0];
  const snapshot = useSourceTags(source?.media_variant_id, location);
  return {
    tags: snapshot.source?.state === "saved" ? snapshot.source.tags : undefined,
    comparison: {
      key: JSON.stringify([proof.releaseId, proof.positionId, variantId]),
      useModel: useLibraryPositionTagEvidenceModel.bind(null, {
        ...proof,
        source,
        primaryRead: location ? { location, snapshot } : undefined,
      }),
    },
  };
}

/** Mount within the keyed evidence panel while its drawer is open. */
function useLibraryPositionTagEvidenceModel(
  {
    releaseId,
    positionId,
    refreshToken,
    source,
    current,
    primaryRead,
  }: LibraryPositionTagEvidenceModelProps,
  locationId: string,
): LibraryPositionTagEvidenceModel {
  const requestKey = JSON.stringify([releaseId, positionId, refreshToken]);
  const [settled, setSettled] = useState<{
    key: string;
    evidence: PositionEvidence;
  }>();
  const evidence: PositionEvidence =
    settled?.key === requestKey ? settled.evidence : { state: "loading" };
  useEffect(() => {
    const controller = new AbortController();
    const finish = (next: PositionEvidence) => {
      if (!controller.signal.aborted) {
        setSettled({ key: requestKey, evidence: next });
      }
    };
    void getLibraryPositionTagComparison(releaseId, positionId, {
      signal: controller.signal,
      cache: "no-store",
    })
      .then((response) => {
        if (response.status === 200) {
          finish({ state: "saved", data: response.data });
        } else {
          finish({ state: "unavailable" });
        }
      })
      .catch(() => finish({ state: "unavailable" }));
    return () => controller.abort();
  }, [releaseId, positionId, requestKey]);

  const variantId = source?.media_variant_id;
  const locations = source?.locations ?? [];
  const location =
    locations.length === 1
      ? locations[0]
      : locations.find(({ location_id }) => location_id === locationId);
  const locationOptions: LibraryPositionTagEvidenceLocation[] = locations.map(
    (item) => ({
      id: item.location_id,
      label: item.relative_path,
      rootId: item.root_id,
    }),
  );
  const shared =
    location &&
    primaryRead?.location.root_id === location.root_id &&
    primaryRead.location.location_id === location.location_id
      ? primaryRead.snapshot
      : undefined;
  const separateRead = useSourceTags(variantId, shared ? undefined : location);
  const sourceTags = shared ?? separateRead;
  const currentState: LibraryPositionTagEvidenceCurrentState =
    current.state === "saved"
      ? { state: "saved", tags: current.tags }
      : { state: current.state };
  const comparison: LibraryPositionTagEvidenceComparisonState =
    evidence.state === "saved"
      ? {
          state: "saved",
          provider: evidence.data.provider,
          overrides: evidence.data.overrides,
        }
      : { state: evidence.state };

  return {
    frame: {
      hasSource: Boolean(source),
      locations: locationOptions,
      locationId: location?.location_id,
    },
    evidence: {
      ...sourceTags,
      locationPath: location?.relative_path,
      current: currentState,
      comparison,
    },
  };
}
