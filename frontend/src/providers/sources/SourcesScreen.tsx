import { useIsMutating } from "@tanstack/react-query";
import { useCallback, useEffect, useRef, useState } from "react";
import { createSource, listSources } from "../../api/generated/client";
import type { SourceRootResponse } from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import type { SourceRegistrationCommands } from "../../ui/features/sources/SourceRegistrationView";
import type { SourceRootListRow } from "../../ui/features/sources/SourceRootList";
import type { SourcesPage } from "../../ui/features/sources/SourcesRouteOutlet";
import { sourceMessage } from "../../ui/features/sources/sourceMessages";
import { browseServerDirectory } from "../components/DirectoryPicker";
import { useSourceCleanupModel } from "./SourceArtifactCleanupPanel";
import { useSourceDetailModel } from "./SourceDetailScreen";
import { useSourceInspectorModel } from "./SourceInspectorScreen";
import { type SourceScansModel, useSourceScansModel } from "./sourceScans";
import {
  message,
  renderSourceError,
  sourceFailure,
  sourceInventoryFacts,
  sourceSettingsMutationKey,
} from "./sourcesApi";

export function useProductionSourcesReaders() {
  const scans = useSourceScansModel();
  return {
    useList: useSourceListModel.bind(null, scans),
    useRoot: useSourceDetailModel.bind(null, scans),
    useLocation: useSourceInspectorModel,
  };
}

const registration: SourceRegistrationCommands = {
  browse: browseServerDirectory,
  register: async ({ name, path, mode }) => {
    try {
      const response = await createSource({
        display_name: name,
        configured_path: path,
        processing_mode: mode,
      });
      if (response.status !== 200) throw sourceFailure("create", response);
      return { ok: true, id: response.data.id };
    } catch (reason) {
      return { ok: false, error: message(reason) };
    }
  },
};

function useSourceListModel(
  scans: SourceScansModel,
): Extract<SourcesPage, { view: "list" }> {
  const { locale } = useI18n();
  const pendingSettings = useIsMutating({
    mutationKey: sourceSettingsMutationKey,
  });
  const t = (
    key: Parameters<typeof sourceMessage>[1],
    values?: Record<string, string | number>,
  ) => sourceMessage(locale, key, values);
  const [sources, setSources] = useState<SourceRootResponse[]>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ReturnType<typeof message> | null>(null);
  const loadRequest = useRef<AbortController | null>(null);

  const load = useCallback(async () => {
    loadRequest.current?.abort();
    const request = new AbortController();
    loadRequest.current = request;
    setBusy(true);
    setError(null);
    try {
      const response = await listSources({
        cache: "no-store",
        signal: request.signal,
      });
      if (request.signal.aborted) return;
      if (response.status !== 200) throw sourceFailure("list", response);
      setSources(response.data.sources || []);
    } catch (reason) {
      if (!request.signal.aborted) setError(message(reason));
    } finally {
      if (!request.signal.aborted) setBusy(false);
    }
  }, []);

  // biome-ignore lint/correctness/useExhaustiveDependencies: A scan revision explicitly requests an authoritative reread.
  useEffect(() => {
    // Returning from the detail screen during a PATCH must not leave this
    // independently rendered list showing the pre-write source settings.
    if (pendingSettings) return;
    void load();
    return () => loadRequest.current?.abort();
  }, [load, scans.revision, pendingSettings]);

  function startScan(rootId: string) {
    // The scan provider records a rejection per root; the alert below the
    // approved list renders it in the current locale.
    void scans.start(rootId);
  }

  const rows: SourceRootListRow[] = (sources ?? []).map((root) => ({
    id: root.id,
    name: root.display_name,
    path: root.configured_path,
    mode: root.processing_mode,
    availability: root.status,
    lastSuccessfulScanAt: root.last_successful_scan_at,
    inventory: sourceInventoryFacts(root),
    scanning: scans.scanning(root.id),
  }));

  const scanErrors = (sources ?? []).flatMap((root) => {
    const scanError = scans.error(root.id);
    return scanError ? [{ root, scanError }] : [];
  });

  // Discovery must finish before a scan can be accepted. Keep the approved
  // list rendering unchanged, but disable its controls meanwhile instead of
  // showing an active-looking button whose press is ignored.
  const scanUnavailable = scans.checking || scans.discoveryError !== null;

  const listState =
    sources === undefined
      ? error
        ? {
            kind: "error" as const,
            message: renderSourceError(error, locale),
            onRetry: () => void load(),
          }
        : { kind: "loading" as const }
      : undefined;

  return {
    view: "list",
    locale,
    ariaBusy: scans.checking,
    registration,
    feedback: {
      status: busy && sources ? t("requestRunning") : undefined,
      listError:
        error && sources
          ? {
              message: renderSourceError(error, locale),
              retry: () => void load(),
            }
          : undefined,
      scanErrors: scanErrors.map(({ root, scanError }) => ({
        id: root.id,
        name: root.display_name,
        message: renderSourceError(scanError, locale),
      })),
      discoveryError: scans.discoveryError
        ? {
            message: renderSourceError(scans.discoveryError, locale),
            retry: () => void scans.discover(),
          }
        : undefined,
      retryLabel: t("retryLoad"),
    },
    rows,
    listState,
    onScan: startScan,
    listDisabled: scanUnavailable && listState === undefined,
    loaded: sources !== undefined,
    cleanup: { useModel: useSourceCleanupModel },
  };
}
