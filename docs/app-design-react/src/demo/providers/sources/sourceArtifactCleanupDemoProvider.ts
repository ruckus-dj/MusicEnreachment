import { useEffect, useRef, useState } from "react";
import type {
  SourceArtifactCleanupCandidate,
  SourceArtifactCleanupResult,
  SourceArtifactCleanupViewProps,
} from "../../../ui/features/sources/SourceArtifactCleanupView";
import { sourceMessage as portableSourceMessage } from "../../../ui/features/sources/sourceMessages";
import type { Locale } from "../../../ui/i18n/types";
import type { SourceFiles } from "../library/catalogData";
import { retainedCopyLabel } from "./retainedCopyPath";
import type { SourceRoot } from "./SourcesScreen";
import { sourceMessage } from "./sourceInventoryMessages";
import {
  eligibleSourceCopies,
  type SourceProcessingState,
} from "./sourceProcessingModel";

type CleanupIdentity = { id: string; createdAt: number };
export type DemoSourceCleanupOperation = CleanupIdentity &
  (
    | { state: "queued"; stage: "queued"; safe_error?: never }
    | { state: "running"; stage: "cleaning_artifacts"; safe_error?: never }
    | { state: "succeeded"; stage: "finished"; safe_error?: never }
    | { state: "failed"; stage: "finished"; safe_error: string }
  );

const candidateLimit = 1000;

/**
 * Host-owned demo execution. Kept above route branches so a cleanup started on
 * Sources keeps its timers, operation and results while the user visits
 * Operations and comes back. The portable panel owns the draft selection.
 */
export type SourceArtifactCleanupDemoExecution = {
  submitted: string[];
  operation?: DemoSourceCleanupOperation;
  failedOperations: readonly DemoSourceCleanupOperation[];
  results?: SourceArtifactCleanupResult[];
  isPending: boolean;
  blocksRoot: (rootId: string) => boolean;
  start: SourceArtifactCleanupViewProps["start"];
};

export function useSourceArtifactCleanupDemoExecution({
  locale,
  processing,
  updateProcessing,
}: {
  locale: Locale;
  processing: SourceProcessingState;
  updateProcessing: (state: SourceProcessingState) => void;
}): SourceArtifactCleanupDemoExecution {
  const [submitted, setSubmitted] = useState<string[]>([]);
  const [operation, setOperation] = useState<DemoSourceCleanupOperation>();
  const [failedOperations, setFailedOperations] = useState<
    DemoSourceCleanupOperation[]
  >([]);
  const [results, setResults] = useState<SourceArtifactCleanupResult[]>();
  const pending = useRef(false);
  const sequence = useRef(0);
  const timers = useRef<Set<number>>(new Set());
  const processingRef = useRef(processing);
  processingRef.current = processing;
  const localeRef = useRef(locale);
  localeRef.current = locale;

  useEffect(() => {
    const scheduled = timers.current;
    return () => {
      for (const timer of scheduled) window.clearTimeout(timer);
      scheduled.clear();
    };
  }, []);

  const schedule = (delay: number, callback: () => void) => {
    const timer = window.setTimeout(() => {
      timers.current.delete(timer);
      callback();
    }, delay);
    timers.current.add(timer);
  };
  const start: SourceArtifactCleanupDemoExecution["start"] = async (ids) => {
    if (!ids.length || ids.length > candidateLimit || pending.current)
      return {
        kind: "rejected",
        error: { type: "message", key: "requestFailed" },
      };
    const frozen = [...ids];
    const currentIds = new Set(
      eligibleSourceCopies(processingRef.current).map((copy) => copy.id),
    );
    if (
      new Set(frozen).size !== frozen.length ||
      frozen.some((id) => !currentIds.has(id))
    )
      return { kind: "stale" };

    const identity = {
      id: `cleanup-${++sequence.current}`,
      createdAt: Date.now(),
    };
    pending.current = true;
    setSubmitted(frozen);
    setResults(undefined);
    setOperation({ ...identity, state: "queued", stage: "queued" });

    schedule(200, () =>
      setOperation({
        ...identity,
        state: "running",
        stage: "cleaning_artifacts",
      }),
    );
    schedule(600, () => {
      const current = processingRef.current;
      const frozenEligible = new Set(
        eligibleSourceCopies(current).map((copy) => copy.id),
      );
      // A later claim can fail without undoing the earlier confirmed items.
      const firstBlocked = frozen.findIndex((id) => !frozenEligible.has(id));
      const claimed = firstBlocked < 0 ? frozen : frozen.slice(0, firstBlocked);

      const removed = new Set(claimed);
      updateProcessing({
        ...current,
        files: current.files.map((file) =>
          file.copyId && removed.has(file.copyId)
            ? { ...file, copyId: undefined }
            : file,
        ),
        copies: current.copies.filter((copy) => !removed.has(copy.id)),
      });
      setResults(
        claimed.map((id) => ({ artifact_id: id, state: "succeeded" })),
      );
      const terminal: DemoSourceCleanupOperation =
        firstBlocked < 0
          ? { ...identity, state: "succeeded", stage: "finished" }
          : {
              ...identity,
              state: "failed",
              stage: "finished",
              safe_error: portableSourceMessage(
                localeRef.current,
                "cleanupSelectionStale",
              ),
            };
      setOperation(terminal);
      if (terminal.state === "failed")
        setFailedOperations((current) => [...current, terminal]);
      pending.current = false;
    });
    return { kind: "accepted", operationId: identity.id };
  };

  const isPending =
    operation?.state === "queued" || operation?.state === "running";

  return {
    submitted,
    operation,
    failedOperations,
    results,
    isPending,
    blocksRoot: (rootId) =>
      isPending &&
      processing.copies.some(
        (copy) => copy.rootId === rootId && submitted.includes(copy.id),
      ),
    start,
  };
}

/**
 * Candidate data plus the current admission command and operation snapshot.
 */
export function sourceArtifactCleanupDemoModel({
  locale,
  roots,
  files,
  processing,
  execution,
}: {
  locale: Locale;
  roots: SourceRoot[];
  files: SourceFiles;
  processing: SourceProcessingState;
  execution: SourceArtifactCleanupDemoExecution;
}): SourceArtifactCleanupViewProps {
  const candidates: SourceArtifactCleanupCandidate[] = eligibleSourceCopies(
    processing,
  )
    .slice(0, candidateLimit)
    .map((copy) => ({
      artifact_id: copy.id,
      source_relative_path:
        retainedCopyLabel(copy, processing, roots, files) ??
        sourceMessage(locale, "copyPathUnavailable"),
      state: "cleanup_eligible",
    }));
  const batchCount = candidates.length;

  return {
    locale,
    candidates,
    batchCount,
    submitted: execution.submitted,
    operation: execution.operation,
    results: execution.results,
    loading: false,
    busy: false,
    isPending: execution.isPending,
    start: execution.start,
  };
}
