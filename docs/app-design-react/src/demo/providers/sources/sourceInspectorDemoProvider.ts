import { renderSourceError } from "../../../ui/features/sources/sourceError";
import type {
  SourceInspectorStepName,
  SourceInspectorStepStatus,
  SourceInspectorViewProps,
} from "../../../ui/features/sources/sourceInspectorModel";
import {
  sourceDetailHref,
  sourcesHref,
} from "../../../ui/features/sources/sourcesRoute";
import { fixtureMatchingProbe } from "../../fixtures/fixtureMatchingReview";
import type { SourceFiles } from "../library/catalogData";
import type { SourceRoot } from "./SourcesScreen";
import {
  inventoryPathStale,
  retainedInventoryLocations,
  scanScopeLocations,
} from "./sourceInventory";
import { sourceMessage } from "./sourceInventoryMessages";
import {
  processSourceQueue,
  retrySourceStep,
  type SourceProcessingState,
} from "./sourceProcessingModel";

const stepNames = {
  audio_inspection: "probe",
  fingerprint: "fingerprint",
} as const;

export function sourceInspectorDemoProvider({
  locale,
  rootId,
  locationId,
  root,
  files,
  processing,
  updateProcessing,
  workDirectory,
  scanning,
}: {
  locale: SourceInspectorViewProps["locale"];
  rootId: string;
  locationId: string;
  root: SourceRoot | undefined;
  files: SourceFiles;
  processing: SourceProcessingState;
  updateProcessing: (state: SourceProcessingState) => void;
  workDirectory: string;
  scanning: boolean;
}): SourceInspectorViewProps {
  const capturedFile = Object.values(files).find((file) =>
    file.locations?.some(
      (item) => item.rootId === rootId && item.id === locationId,
    ),
  );
  const capturedProbe = fixtureMatchingProbe(capturedFile);
  const location = root
    ? (retainedInventoryLocations(files, root).find(
        (item) => item.id === locationId,
      ) ??
      (capturedProbe
        ? scanScopeLocations(files, root).find((item) => item.id === locationId)
        : undefined))
    : undefined;
  const probe =
    location && capturedProbe ? { result: capturedProbe } : undefined;
  const stale = root ? inventoryPathStale(root) : false;
  const fileId = `${rootId}:${locationId}`;
  const work = location
    ? processing.files.find((item) => item.id === fileId)
    : undefined;
  const pending =
    !!work &&
    !work.blockedReason &&
    (work.status === "queued" || work.status === "running");
  const canRetry =
    root?.available === true &&
    !scanning &&
    !pending &&
    !stale &&
    (root.mode !== "staged" || !!workDirectory);
  const steps: Partial<
    Record<SourceInspectorStepName, SourceInspectorStepStatus>
  > = {};
  const retryAvailable: Partial<Record<SourceInspectorStepName, boolean>> = {};
  for (const step of work?.steps ?? []) {
    const name = stepNames[step.id];
    steps[name] = {
      state: step.status,
      safeError: step.error ? sourceMessage(locale, step.error) : undefined,
    };
    retryAvailable[name] = canRetry && step.status === "failed";
  }
  if (probe && !steps.probe) steps.probe = { state: "succeeded" };
  const onRetryStep = (name: SourceInspectorStepName) => {
    if (!retryAvailable[name]) return;
    const step = work?.steps.find((item) => stepNames[item.id] === name);
    if (step)
      updateProcessing(
        processSourceQueue(
          retrySourceStep(processing, fileId, step.id),
          rootId,
          fileId,
        ),
      );
  };
  const copy = work?.copyId
    ? processing.copies.find((item) => item.id === work.copyId)
    : undefined;
  const inventoryPath = root?.inventoryPath ?? root?.path;
  const prefix = inventoryPath
    ? `${inventoryPath.replace(/\/+$/, "")}/`
    : undefined;
  const relativePath =
    prefix && location?.path.startsWith(prefix)
      ? location.path.slice(prefix.length)
      : undefined;
  return {
    locale,
    sourcesHref: sourcesHref,
    sourceHref: sourceDetailHref(rootId),
    file:
      root && location
        ? {
            relativePath,
            inventoryPath,
            sizeBytes: location.size,
            modifiedAt:
              location.mtime && Number.isFinite(Date.parse(location.mtime))
                ? location.mtime
                : undefined,
            availability:
              root.available === null
                ? "unknown"
                : root.available
                  ? "available"
                  : "unavailable",
            stale,
          }
        : undefined,
    steps,
    probe: steps.probe?.state === "succeeded" ? probe : undefined,
    retryAvailable,
    onRetryStep,
    artifact: copy
      ? {
          state: copy.status,
          requestedSteps: [],
          requestedStepsKnown: false,
          reusedFromOtherOperation: false,
        }
      : undefined,
    fingerprintRerunAvailable: false,
    onRerunFingerprint: () => {},
    fingerprintReady: steps.fingerprint?.state === "succeeded",
    loading: false,
    busy: false,
    pending,
    operationState: pending ? work.status : undefined,
    streamInterrupted: false,
    error:
      root && location
        ? undefined
        : renderSourceError(
            { type: "message", key: "inspectorNotFound" },
            locale,
          ),
  };
}
