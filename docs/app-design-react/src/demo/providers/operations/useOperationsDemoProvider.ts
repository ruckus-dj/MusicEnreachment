import { useCallback, useEffect, useRef, useState } from "react";
import type { OperationsPipelineSnapshot } from "../../../ui/features/operations/pipelineSnapshot";
import {
  type OriginalTrack,
  originalReleases,
  recoveryFixture,
} from "../library/catalogData";
import type { DeletionOperation } from "../library/DeletionRequest";
import type { ManagedPublicationDeletionResult } from "../publication/managedPublicationDeletionModel";

type OperationMessage =
  | "abandoned"
  | "dismissed"
  | "recoveryFailed"
  | "recoveryRegistered"
  | "removalSucceeded"
  | "removalStale"
  | "removalRetry"
  | "removalConflict";

/** Demo scheduling: admission is visible before the provider settles the work. */
const demoOperationStartDelayMs = 400;
const demoOperationSettleDelayMs = 800;

/** The demo reads a pipeline snapshot after admission, then advances stages. */
const demoPipelineLoadingDelayMs = 250;
const demoPipelineStepDelayMs = 1200;

export type DemoOperationStatus = "queued" | "running" | "failed" | "succeeded";
type DemoDeletionFailure = "retry" | "conflict" | "stale";

export interface DemoDeletionState {
  status: DemoOperationStatus;
  /** Present only after the provider settles a removal without success. */
  failure?: DemoDeletionFailure;
}

/** One publication queued by the demo catalog while its operation is outstanding. */
export interface DemoPublicationJob {
  id: string;
  releaseId: string;
  positionId: string;
  title: string;
  createdAt: number;
}

const emptyPublicationJobs: readonly DemoPublicationJob[] = [];

const activeScanId = "5f1c2b7a-9d34-4c8e-8f0a-6b2d1e3c4a55";
const settledScanId = "1a7d9e42-3b8c-4f6a-9c1d-2e5b7f8a0c33";
const analysisOperationId = "7c2d9f80-1a4b-4e6c-bd35-9a0f8e7d6602";
const secondAnalysisOperationId = "e34a6c19-2b7f-4d58-8a06-1c9d5e4b7703";
const matchingOperationId = "2f8b5d70-4c1a-49e3-8b25-6d0a7c3f8804";
const publicationOperationId = "9d1e7b42-8a3c-4f60-b7d1-5e2c9a0b9905";
const musicBrainzOperationId = "6a3c8e15-5d2b-4a97-9c04-7f1e6b2d8806";
const musicBrainzRetryOperationId = "ae3c8e15-5d2b-4a97-9c04-7f1e6b2d8806";
const acoustIdOperationId = "b7e2f4d1-0c6a-4b83-95e7-3a8d1c5f7707";
const settledAt = "2026-11-30T19:42:00Z";

const pipelineSnapshots: readonly OperationsPipelineSnapshot[] = [
  {
    status: "ready",
    pools: [
      {
        name: "source-scan",
        busy: 1,
        limit: 4,
        ready: 2,
        running: [{ kind: "scan_source", operationId: activeScanId }],
      },
      {
        name: "source_analysis",
        busy: 2,
        limit: 4,
        ready: 18,
        running: [
          { kind: "analyze_source", operationId: analysisOperationId },
          {
            kind: "analyze_source",
            operationId: secondAnalysisOperationId,
          },
        ],
      },
      {
        name: "incoming-grouping",
        busy: 0,
        limit: 4,
        ready: 0,
        running: [],
      },
      {
        name: "publication-preparation",
        busy: 0,
        limit: 4,
        ready: 0,
        running: [],
      },
      {
        name: "matching-local",
        busy: 0,
        limit: 4,
        ready: 5,
        running: [],
      },
      {
        name: "publication",
        busy: 1,
        limit: 1,
        ready: 3,
        running: [
          { kind: "publish_track_v1", operationId: publicationOperationId },
        ],
      },
      {
        name: "provider-musicbrainz",
        busy: 1,
        limit: 2,
        ready: 2,
        running: [
          {
            kind: "provider_release_lookup",
            operationId: musicBrainzOperationId,
            providerState: "waiting_http_slot",
          },
        ],
      },
      {
        name: "provider-lrclib",
        busy: 0,
        limit: 1,
        ready: 0,
        running: [],
      },
      {
        name: "provider-acoustid",
        busy: 1,
        limit: 1,
        ready: 0,
        running: [
          {
            kind: "provider_acoustid_lookup",
            operationId: acoustIdOperationId,
            providerState: "reading_cache",
          },
        ],
      },
    ],
    subprocesses: { busy: 2, limit: 4 },
    runs: [
      {
        scanId: activeScanId,
        attempt: 2,
        target: "Входящие",
        stages: [
          { name: "scan", pending: 1, errors: 0, manual: 0 },
          { name: "analysis", pending: 18, errors: 0, manual: 0 },
          { name: "grouping", pending: 1, errors: 0, manual: 0 },
          {
            name: "matching",
            pending: 5,
            errors: 0,
            manual: 0,
            workload: {
              active: 2,
              ready: 1,
              waitingDependency: 2,
              delayed: 0,
              blocked: 0,
              failed: 0,
              partial: true,
            },
          },
          { name: "publication", pending: 3, errors: 0, manual: 0 },
        ],
      },
      {
        scanId: settledScanId,
        attempt: 1,
        target: "Музыкальная библиотека",
        finishedAt: settledAt,
        stages: [
          { name: "scan", pending: 0, errors: 0, manual: 0 },
          { name: "analysis", pending: 0, errors: 1, manual: 0 },
          { name: "grouping", pending: 0, errors: 0, manual: 0 },
          { name: "matching", pending: 0, errors: 0, manual: 1 },
          { name: "publication", pending: 0, errors: 0, manual: 0 },
        ],
      },
    ],
  },
  {
    status: "ready",
    pools: [
      {
        name: "source-scan",
        busy: 1,
        limit: 4,
        ready: 1,
        running: [{ kind: "scan_source", operationId: activeScanId }],
      },
      {
        name: "source_analysis",
        busy: 3,
        limit: 4,
        ready: 9,
        running: [
          { kind: "analyze_source", operationId: analysisOperationId },
          {
            kind: "analyze_source",
            operationId: secondAnalysisOperationId,
          },
          { kind: "analyze_source" },
        ],
      },
      {
        name: "incoming-grouping",
        busy: 0,
        limit: 4,
        ready: 0,
        running: [],
      },
      {
        name: "publication-preparation",
        busy: 0,
        limit: 4,
        ready: 0,
        running: [],
      },
      {
        name: "matching-local",
        busy: 1,
        limit: 4,
        ready: 4,
        running: [
          { kind: "matching_evaluation_v1", operationId: matchingOperationId },
        ],
      },
      {
        name: "publication",
        busy: 1,
        limit: 1,
        ready: 2,
        running: [
          { kind: "publish_track_v1", operationId: publicationOperationId },
        ],
      },
      {
        name: "provider-musicbrainz",
        busy: 1,
        limit: 2,
        ready: 1,
        running: [
          {
            kind: "provider_release_lookup",
            operationId: musicBrainzOperationId,
            providerState: "http_request",
          },
        ],
      },
      {
        name: "provider-lrclib",
        busy: 0,
        limit: 1,
        ready: 0,
        running: [],
      },
      {
        name: "provider-acoustid",
        busy: 1,
        limit: 1,
        ready: 2,
        running: [
          {
            kind: "provider_acoustid_lookup",
            operationId: acoustIdOperationId,
            providerState: "processing_response",
          },
        ],
      },
    ],
    subprocesses: { busy: 3, limit: 4 },
    runs: [
      {
        scanId: activeScanId,
        attempt: 2,
        target: "Входящие",
        stages: [
          { name: "scan", pending: 1, errors: 0, manual: 0 },
          { name: "analysis", pending: 9, errors: 0, manual: 0 },
          { name: "grouping", pending: 1, errors: 0, manual: 0 },
          {
            name: "matching",
            pending: 4,
            errors: 1,
            manual: 0,
            workload: {
              active: 1,
              ready: 1,
              waitingDependency: 1,
              delayed: 1,
              blocked: 1,
              failed: 1,
            },
          },
          {
            name: "publication",
            pending: 2,
            errors: 1,
            manual: 0,
            retry: {
              positions: 1,
              scheduledAt: "2026-11-30T19:44:00Z",
              riverJobId: "9007199254740993",
              jobKind: "automatic_album_position_v1",
              riverAttempt: 2,
              deliveryReason: "database_contention",
            },
          },
        ],
      },
      {
        scanId: settledScanId,
        attempt: 1,
        target: "Музыкальная библиотека",
        finishedAt: settledAt,
        stages: [
          { name: "scan", pending: 0, errors: 0, manual: 0 },
          { name: "analysis", pending: 0, errors: 1, manual: 0 },
          { name: "grouping", pending: 0, errors: 0, manual: 0 },
          { name: "matching", pending: 0, errors: 0, manual: 1 },
          { name: "publication", pending: 0, errors: 0, manual: 0 },
        ],
      },
    ],
  },
  {
    status: "ready",
    pools: [
      {
        name: "source-scan",
        busy: 0,
        limit: 4,
        ready: 0,
        running: [],
      },
      {
        name: "source_analysis",
        busy: 1,
        limit: 4,
        ready: 3,
        running: [{ kind: "analyze_source" }],
      },
      {
        name: "incoming-grouping",
        busy: 0,
        limit: 4,
        ready: 0,
        running: [],
      },
      {
        name: "publication-preparation",
        busy: 0,
        limit: 4,
        ready: 0,
        running: [],
      },
      {
        name: "matching-local",
        busy: 1,
        limit: 4,
        ready: 0,
        running: [
          { kind: "matching_evaluation_v1", operationId: matchingOperationId },
        ],
      },
      {
        name: "publication",
        busy: 1,
        limit: 1,
        ready: 1,
        running: [
          { kind: "publish_track_v1", operationId: publicationOperationId },
        ],
      },
      {
        name: "provider-musicbrainz",
        busy: 2,
        limit: 2,
        ready: 0,
        running: [
          {
            kind: "provider_release_lookup",
            operationId: musicBrainzOperationId,
            providerState: "saving_result",
          },
          {
            kind: "provider_artist_search",
            operationId: musicBrainzRetryOperationId,
            providerState: "deferred_retry",
          },
        ],
      },
      {
        name: "provider-lrclib",
        busy: 0,
        limit: 1,
        ready: 0,
        running: [],
      },
      {
        name: "provider-acoustid",
        busy: 1,
        limit: 1,
        ready: 0,
        running: [
          {
            kind: "provider_acoustid_lookup",
            operationId: acoustIdOperationId,
            providerState: "waiting_rate_limit",
          },
        ],
      },
    ],
    subprocesses: { busy: 1, limit: 4 },
    scheduledRetries: [
      {
        id: 8,
        kind: "library_edition_artwork_v1",
        riverAttempt: 2,
        deliveryReason: "http_status",
        deliveryHTTPStatus: 503,
        at: "2026-11-30T19:44:00Z",
      },
    ],
    recentDeliveryFailures: [
      {
        id: 5,
        kind: "library_artist_photo_v1",
        riverAttempt: 5,
        deliveryReason: "network_error",
        at: settledAt,
      },
    ],
    runs: [
      {
        scanId: activeScanId,
        attempt: 2,
        target: "Входящие",
        stages: [
          { name: "scan", pending: 0, errors: 0, manual: 0 },
          { name: "analysis", pending: 3, errors: 0, manual: 0 },
          { name: "grouping", pending: 1, errors: 0, manual: 0 },
          {
            name: "matching",
            pending: 0,
            errors: 0,
            manual: 1,
            workload: {
              active: 0,
              ready: 0,
              waitingDependency: 0,
              delayed: 0,
              blocked: 0,
              failed: 0,
            },
          },
          { name: "publication", pending: 1, errors: 0, manual: 0 },
        ],
      },
      {
        scanId: settledScanId,
        attempt: 1,
        target: "Музыкальная библиотека",
        finishedAt: settledAt,
        stages: [
          { name: "scan", pending: 0, errors: 0, manual: 0 },
          { name: "analysis", pending: 0, errors: 1, manual: 0 },
          { name: "grouping", pending: 0, errors: 0, manual: 0 },
          { name: "matching", pending: 0, errors: 0, manual: 1 },
          { name: "publication", pending: 0, errors: 0, manual: 0 },
        ],
      },
    ],
  },
  {
    status: "ready",
    pools: [
      {
        name: "source-scan",
        busy: 0,
        limit: 4,
        ready: 0,
        running: [],
      },
      {
        name: "source_analysis",
        busy: 0,
        limit: 4,
        ready: 0,
        running: [],
      },
      {
        name: "incoming-grouping",
        busy: 0,
        limit: 4,
        ready: 0,
        running: [],
      },
      {
        name: "publication-preparation",
        busy: 0,
        limit: 4,
        ready: 0,
        running: [],
      },
      {
        name: "matching-local",
        busy: 0,
        limit: 4,
        ready: 0,
        running: [],
      },
      {
        name: "publication",
        busy: 0,
        limit: 1,
        ready: 0,
        running: [],
      },
      {
        name: "provider-musicbrainz",
        busy: 0,
        limit: 2,
        ready: 0,
        running: [],
      },
      {
        name: "provider-lrclib",
        busy: 0,
        limit: 1,
        ready: 0,
        running: [],
      },
      {
        name: "provider-acoustid",
        busy: 0,
        limit: 1,
        ready: 0,
        running: [],
      },
    ],
    subprocesses: { busy: 0, limit: 4 },
    runs: [
      {
        scanId: activeScanId,
        attempt: 2,
        target: "Входящие",
        finishedAt: settledAt,
        stages: [
          { name: "scan", pending: 0, errors: 0, manual: 0 },
          { name: "analysis", pending: 0, errors: 0, manual: 0 },
          { name: "grouping", pending: 0, errors: 0, manual: 0 },
          {
            name: "matching",
            pending: 0,
            errors: 0,
            manual: 1,
            workload: {
              active: 0,
              ready: 0,
              waitingDependency: 0,
              delayed: 0,
              blocked: 0,
              failed: 0,
            },
          },
          { name: "publication", pending: 0, errors: 0, manual: 0 },
        ],
      },
      {
        scanId: settledScanId,
        attempt: 1,
        target: "Музыкальная библиотека",
        finishedAt: settledAt,
        stages: [
          { name: "scan", pending: 0, errors: 0, manual: 0 },
          { name: "analysis", pending: 0, errors: 1, manual: 0 },
          { name: "grouping", pending: 0, errors: 0, manual: 0 },
          { name: "matching", pending: 0, errors: 0, manual: 1 },
          { name: "publication", pending: 0, errors: 0, manual: 0 },
        ],
      },
    ],
  },
];

const initialPipeline: OperationsPipelineSnapshot = { status: "loading" };

function demoPipelineSnapshot(step: number): OperationsPipelineSnapshot {
  const snapshot = pipelineSnapshots[step];
  if (snapshot.status !== "ready") return snapshot;
  return {
    ...snapshot,
    pools: [
      ...(snapshot.pools ?? []).map((pool) =>
        pool.name === "incoming-grouping" ? { ...pool, limit: 1 } : pool,
      ),
      ...[
        "provider-apple-music",
        "provider-cover-art-archive",
        "provider-wikimedia",
      ].map((name) => ({ name, busy: 0, limit: 1, ready: 0, running: [] })),
    ],
  };
}

type RecoveredSnapshot = NonNullable<OriginalTrack["published"]>;

interface OperationsDemoInitialState {
  signals?: DemoOperationStatus;
  recovery?: DemoOperationStatus;
}

interface OperationsDemoProviderOptions {
  deletions: DeletionOperation[];
  /** Applies the confirmed scope and reports the resulting operation state. */
  settleDeletion: (
    operation: DeletionOperation,
  ) => ManagedPublicationDeletionResult;
  dismissDeletion?: (operation: DeletionOperation) => void;
  recover: (snapshot: RecoveredSnapshot) => boolean | undefined;
  initialState?: OperationsDemoInitialState;
  /** Publication jobs owned by the demo catalog; their progress lives here. */
  publicationJobs?: readonly DemoPublicationJob[];
  /** Applies one job to the latest catalog; false means it no longer applies. */
  settlePublication?: (job: DemoPublicationJob) => boolean;
}

export interface OperationsDemoProvider {
  signals: DemoOperationStatus;
  recovery: DemoOperationStatus;
  mandatoryArtistSearchWaiting?: boolean;
  deletionStates: ReadonlyMap<DeletionOperation, DemoDeletionState>;
  /** Present after publication scheduling starts; tests may build providers without it. */
  publicationStates?: ReadonlyMap<string, DemoOperationStatus>;
  publicationJobs?: readonly DemoPublicationJob[];
  pipeline: OperationsPipelineSnapshot;
  notice: OperationMessage | "";
  refresh: () => void;
  isRefreshing: boolean;
  reset: () => void;
  retrySignals: () => void;
  dismissSignals: () => void;
  abandonSignals: () => void;
  retryRecovery: () => void;
  dismissRecovery: () => void;
  retryDeletion: (operation: DeletionOperation) => void;
  dismissDeletion: (operation: DeletionOperation) => void;
}

function frozenRecoverySnapshot(): RecoveredSnapshot | null {
  const frozen = originalReleases
    .flatMap((release) => release.tracks)
    .find((track) => track.id === recoveryFixture.trackId)?.published;
  return frozen
    ? { ...structuredClone(frozen), path: recoveryFixture.targetPath }
    : null;
}

/**
 * Demo operations lifecycle. It lives above the Operations screen so queued
 * removals keep settling while the operator is on another route; there is no
 * user-driven "complete removal" step. Publication jobs admitted by the demo
 * catalog settle one at a time against the latest catalog. Simulated recovery
 * happens on retry.
 */
export function useOperationsDemoProvider({
  deletions,
  settleDeletion,
  dismissDeletion: onDismissDeletion,
  recover,
  initialState,
  publicationJobs = emptyPublicationJobs,
  settlePublication,
}: OperationsDemoProviderOptions): OperationsDemoProvider {
  const [signals, setSignals] = useState<DemoOperationStatus>(
    initialState?.signals ?? "failed",
  );
  const [recovery, setRecovery] = useState<DemoOperationStatus>(
    initialState?.recovery ?? "failed",
  );
  const [deletionStates, setDeletionStates] = useState<
    Map<DeletionOperation, DemoDeletionState>
  >(() => new Map());
  const [publicationStates, setPublicationStates] = useState<
    Map<string, DemoOperationStatus>
  >(() => new Map());
  const [notice, setNotice] = useState<OperationMessage | "">("");
  const [isRefreshing, setRefreshing] = useState(false);
  const [pipeline, setPipeline] =
    useState<OperationsPipelineSnapshot>(initialPipeline);
  const [pipelineStep, setPipelineStep] = useState(0);
  useEffect(() => {
    if (pipeline.status !== "loading") return;
    const timer = setTimeout(
      () => setPipeline(demoPipelineSnapshot(0)),
      demoPipelineLoadingDelayMs,
    );
    return () => clearTimeout(timer);
  }, [pipeline.status]);
  useEffect(() => {
    if (pipeline.status !== "ready") return;
    if (pipelineStep >= pipelineSnapshots.length - 1) return;
    const timer = setTimeout(() => {
      const next = pipelineStep + 1;
      setPipelineStep(next);
      setPipeline(demoPipelineSnapshot(next));
    }, demoPipelineStepDelayMs);
    return () => clearTimeout(timer);
  }, [pipeline.status, pipelineStep]);
  useEffect(() => {
    if (!isRefreshing) return;
    const timer = setTimeout(
      () => setRefreshing(false),
      demoOperationStartDelayMs,
    );
    return () => clearTimeout(timer);
  }, [isRefreshing]);
  const settleDeletionRef = useRef(settleDeletion);
  const dismissDeletionRef = useRef(onDismissDeletion);
  const recoverRef = useRef(recover);
  const settlePublicationRef = useRef(settlePublication);
  const publicationJobsRef = useRef(publicationJobs);
  // Timer callbacks need the latest projection of the demo catalog state.
  settleDeletionRef.current = settleDeletion;
  dismissDeletionRef.current = onDismissDeletion;
  recoverRef.current = recover;
  settlePublicationRef.current = settlePublication;
  publicationJobsRef.current = publicationJobs;

  useEffect(() => {
    setDeletionStates((previous) => {
      const present = new Set(deletions);
      let changed = false;
      const next = new Map(previous);
      for (const operation of deletions) {
        if (next.has(operation)) continue;
        next.set(operation, { status: "queued" });
        changed = true;
      }
      for (const operation of next.keys()) {
        if (present.has(operation)) continue;
        next.delete(operation);
        changed = true;
      }
      return changed ? next : previous;
    });
  }, [deletions]);

  useEffect(() => {
    setPublicationStates((previous) => {
      const present = new Set(publicationJobs.map((job) => job.id));
      let changed = false;
      const next = new Map(previous);
      for (const job of publicationJobs) {
        if (next.has(job.id)) continue;
        next.set(job.id, "queued");
        changed = true;
      }
      for (const id of next.keys()) {
        if (present.has(id)) continue;
        next.delete(id);
        changed = true;
      }
      return changed ? next : previous;
    });
  }, [publicationJobs]);

  useEffect(() => {
    if (signals !== "queued") return;
    const timer = setTimeout(
      () => setSignals("running"),
      demoOperationStartDelayMs,
    );
    return () => clearTimeout(timer);
  }, [signals]);

  useEffect(() => {
    if (signals !== "running") return;
    const timer = setTimeout(() => {
      setSignals("succeeded");
    }, demoOperationSettleDelayMs);
    return () => clearTimeout(timer);
  }, [signals]);

  useEffect(() => {
    if (recovery !== "queued") return;
    const timer = setTimeout(
      () => setRecovery("running"),
      demoOperationStartDelayMs,
    );
    return () => clearTimeout(timer);
  }, [recovery]);

  useEffect(() => {
    if (recovery !== "running") return;
    const timer = setTimeout(() => {
      const snapshot = frozenRecoverySnapshot();
      // The provider performs the former result check on retry; the dialog
      // based on explicit fixture observations is no longer part of the UI.
      const accepted =
        snapshot !== null &&
        recoveryFixture.tagsMatch &&
        recoveryFixture.technicalMatch &&
        recoveryFixture.authorityCurrent &&
        recoverRef.current(snapshot) !== false;
      setRecovery(accepted ? "succeeded" : "failed");
      setNotice(accepted ? "recoveryRegistered" : "recoveryFailed");
    }, demoOperationSettleDelayMs);
    return () => clearTimeout(timer);
  }, [recovery]);

  useEffect(() => {
    // Apply one removal at a time against the latest catalog, never commit
    // two removals computed from the same demo snapshot.
    const active =
      [...deletionStates].find(([, state]) => state.status === "running") ??
      [...deletionStates].find(([, state]) => state.status === "queued");
    if (!active) return;
    const [operation, state] = active;
    let timer: ReturnType<typeof setTimeout>;
    if (state.status === "queued") {
      timer = setTimeout(() => {
        setDeletionStates((previous) => {
          const current = previous.get(operation);
          if (current?.status !== "queued") return previous;
          return new Map(previous).set(operation, { status: "running" });
        });
      }, demoOperationStartDelayMs);
    } else {
      timer = setTimeout(() => {
        const result = settleDeletionRef.current(operation);
        setDeletionStates((previous) => {
          const current = previous.get(operation);
          if (current?.status !== "running") return previous;
          return new Map(previous).set(
            operation,
            result === "completed"
              ? { status: "succeeded" }
              : { status: "failed", failure: result },
          );
        });
        setNotice(
          result === "completed"
            ? "removalSucceeded"
            : result === "stale"
              ? "removalStale"
              : result === "conflict"
                ? "removalConflict"
                : "removalRetry",
        );
      }, demoOperationSettleDelayMs);
    }
    return () => clearTimeout(timer);
  }, [deletionStates]);

  // One active publication at a time. Deriving it during render keeps an
  // unrelated queued addition from restarting the running job's timer.
  const activePublication =
    [...publicationStates].find(([, status]) => status === "running") ??
    [...publicationStates].find(([, status]) => status === "queued");
  const activePublicationId = activePublication?.[0];
  const activePublicationStatus = activePublication?.[1];

  useEffect(() => {
    // Publish one queued job at a time against the latest live catalog. A
    // failed job stays visible without preventing later jobs from running.
    if (
      activePublicationId === undefined ||
      activePublicationStatus === undefined
    )
      return;
    let timer: ReturnType<typeof setTimeout>;
    if (activePublicationStatus === "queued") {
      timer = setTimeout(() => {
        setPublicationStates((previous) =>
          previous.get(activePublicationId) === "queued"
            ? new Map(previous).set(activePublicationId, "running")
            : previous,
        );
      }, demoOperationStartDelayMs);
    } else {
      timer = setTimeout(() => {
        const job = publicationJobsRef.current.find(
          (candidate) => candidate.id === activePublicationId,
        );
        const accepted =
          job !== undefined && settlePublicationRef.current?.(job) === true;
        setPublicationStates((previous) => {
          if (previous.get(activePublicationId) !== "running") return previous;
          const next = new Map(previous);
          if (job === undefined) next.delete(activePublicationId);
          else next.set(activePublicationId, accepted ? "succeeded" : "failed");
          return next;
        });
      }, demoOperationSettleDelayMs);
    }
    return () => clearTimeout(timer);
  }, [activePublicationId, activePublicationStatus]);

  const retrySignals = useCallback(() => {
    setSignals((current) => (current === "failed" ? "queued" : current));
  }, []);

  const dismissSignals = useCallback(() => {
    setSignals("succeeded");
    setNotice("dismissed");
  }, []);

  const abandonSignals = useCallback(() => {
    setSignals("succeeded");
    setNotice("abandoned");
  }, []);

  const retryRecovery = useCallback(() => {
    setRecovery((current) => (current === "failed" ? "queued" : current));
  }, []);

  const dismissRecovery = useCallback(() => {
    setRecovery("succeeded");
    setNotice("dismissed");
  }, []);

  const retryDeletion = useCallback((operation: DeletionOperation) => {
    setDeletionStates((previous) => {
      const current = previous.get(operation);
      if (
        !current ||
        current.status !== "failed" ||
        current.failure === "stale"
      )
        return previous;
      return new Map(previous).set(operation, { status: "queued" });
    });
  }, []);

  const dismissDeletion = useCallback((operation: DeletionOperation) => {
    setDeletionStates((previous) => {
      if (!previous.has(operation)) return previous;
      return new Map(previous).set(operation, { status: "succeeded" });
    });
    dismissDeletionRef.current?.(operation);
    setNotice("dismissed");
  }, []);

  return {
    signals,
    recovery,
    mandatoryArtistSearchWaiting: pipelineStep === 2,
    deletionStates,
    publicationStates,
    publicationJobs,
    pipeline,
    notice,
    refresh: () => setRefreshing(true),
    isRefreshing,
    reset: () => {
      setSignals("succeeded");
      setRecovery("succeeded");
      setDeletionStates(new Map());
      setPublicationStates(new Map());
      setPipeline(initialPipeline);
      setPipelineStep(0);
      setNotice("");
      setRefreshing(false);
    },
    retrySignals,
    dismissSignals,
    abandonSignals,
    retryRecovery,
    dismissRecovery,
    retryDeletion,
    dismissDeletion,
  };
}
