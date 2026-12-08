import { useMemo } from "react";
import { useI18n } from "../../app/i18n/host";
import type { SourceCleanupModel } from "../../ui/features/sources/SourceCleanupOutlet";
import { renderSourceError } from "./sourcesApi";
import { useSourceArtifactCleanup } from "./useSourceArtifactCleanup";

/**
 * The portable list mounts this reader only while the loaded list is on screen.
 */
export function useSourceCleanupModel(): SourceCleanupModel {
  const { locale } = useI18n();
  const cleanup = useSourceArtifactCleanup();
  const error = useMemo(
    () =>
      cleanup.error
        ? { text: renderSourceError(cleanup.error, locale) }
        : undefined,
    [cleanup.error, locale],
  );

  return {
    locale,
    candidates: cleanup.candidates,
    batchCount: cleanup.batchCount,
    submitted: cleanup.submitted,
    operation: cleanup.operation,
    results: cleanup.results,
    loading: cleanup.loading,
    busy: cleanup.busy,
    isPending: cleanup.isPending,
    error,
    streamError: cleanup.streamError,
    onLoad: () => void cleanup.load(),
    start: cleanup.start,
  };
}
