import {
  useIsMutating,
  useMutation,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import {
  deleteSource,
  getGetSourceQueryKey,
  getSource,
  updateSource,
} from "../../api/generated/client";
import { useI18n } from "../../app/i18n/host";
import type { SourcesPage } from "../../ui/features/sources/SourcesRouteOutlet";
import { sourceMessage } from "../../ui/features/sources/sourceMessages";
import type {
  SourceRemovalSnapshot,
  SourceRootChange,
  SourceRootRemovalModel,
  SourceRootUpdate,
} from "../../ui/features/sources/sourceRootCommands";
import { browseServerDirectory } from "../components/DirectoryPicker";
import { incomingGroupCountQueryKey } from "../incoming/incomingGroupsQueryKeys";
import { useSourceLocationsModel } from "./SourceLocations";
import { useSourceScanPanel } from "./SourceScanControl";
import type { SourceScansModel } from "./sourceScans";
import {
  message,
  renderSourceError,
  sourceError,
  sourceFailure,
  sourceInventoryFacts,
  sourceResponseError,
  sourceSettingsMutationKey,
} from "./sourcesApi";

export function useSourceDetailModel(
  scans: SourceScansModel,
  sourceId: string,
): Extract<SourcesPage, { view: "detail" }> {
  const { locale } = useI18n();
  const queryClient = useQueryClient();
  const scanRevision = scans.rootRevision(sourceId);
  const previousScanRevision = useRef(scanRevision);
  const queryKey = getGetSourceQueryKey(sourceId);
  const mutationFilter = {
    mutationKey: [...sourceSettingsMutationKey, sourceId],
    exact: true,
  };
  const saving = useIsMutating(mutationFilter) !== 0;
  const removalFilter = {
    mutationKey: ["source-removal", sourceId],
    exact: true,
  };
  const deleting = useIsMutating(removalFilter) !== 0;
  const t = (
    key: Parameters<typeof sourceMessage>[1],
    values?: Record<string, string | number>,
  ) => sourceMessage(locale, key, values);
  function refreshIncomingGroupCount() {
    void queryClient.invalidateQueries({
      queryKey: incomingGroupCountQueryKey(),
      exact: true,
    });
  }

  const rootQuery = useQuery({
    queryKey,
    // This read and the write fence outlive a card mount: back/forward during a
    // write must not start a stale GET or lose the authoritative PATCH result.
    enabled: !saving,
    retry: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    queryFn: async ({ signal }) => {
      const response = await getSource(sourceId, {
        cache: "no-store",
        signal,
      });
      if (response.status !== 200) throw sourceFailure("read", response);
      return response.data;
    },
  });
  const root = rootQuery.data;
  const { error, isFetching: reading } = rootQuery;
  const busy = reading || saving || deleting;
  const scanModel = useSourceScanPanel(scans, root, saving);

  const settings = useMutation({
    mutationKey: mutationFilter.mutationKey,
    networkMode: "always",
    retry: false,
    mutationFn: async (change: SourceRootChange) => {
      await queryClient.cancelQueries({ queryKey, exact: true });
      const body =
        change.field === "name"
          ? { display_name: change.value }
          : change.field === "path"
            ? { configured_path: change.value }
            : { processing_mode: change.value };
      const response = await updateSource(sourceId, body);
      if (response.status === 409)
        throw sourceResponseError(response, sourceError("sourceEditConflict"));
      if (response.status === 400 && change.field !== "path")
        throw sourceResponseError(response, sourceError("editUnavailable"));
      if (response.status !== 200) throw sourceFailure("edit", response);
      return response.data;
    },
    onSuccess: (next) => {
      queryClient.setQueryData(queryKey, next);
      refreshIncomingGroupCount();
    },
    onSettled: () => {
      // Covers a scan that completed while the query was disabled and a write
      // with a missing reply. Re-enable then reread; never retry the write.
      void queryClient.invalidateQueries({
        queryKey,
        exact: true,
        refetchType: "none",
      });
    },
  });

  const deletion = useMutation({
    mutationKey: removalFilter.mutationKey,
    networkMode: "always",
    retry: false,
    mutationFn: async (confirmed: SourceRemovalSnapshot) => {
      // The server checks the frozen scope and any active work atomically.
      const response = await deleteSource(sourceId, {
        confirmed_path: confirmed.path,
        confirmed_location_count: confirmed.locationCount,
      });
      if (response.status !== 204) throw sourceFailure("delete", response);
    },
    onSuccess: () => {
      refreshIncomingGroupCount();
      queryClient.removeQueries({ queryKey, exact: true });
    },
  });

  useEffect(() => {
    if (scanRevision === previousScanRevision.current) return;
    previousScanRevision.current = scanRevision;
    void queryClient.invalidateQueries({
      queryKey: getGetSourceQueryKey(sourceId),
      exact: true,
    });
  }, [queryClient, scanRevision, sourceId]);
  const mutating = () =>
    queryClient.isMutating(mutationFilter) !== 0 ||
    queryClient.isMutating(removalFilter) !== 0;
  const update: SourceRootUpdate = async (change) => {
    if (mutating())
      return { ok: false, error: sourceError("sourceEditConflict") };
    try {
      await settings.mutateAsync(change);
      return { ok: true };
    } catch (reason) {
      return { ok: false, error: message(reason) };
    }
  };

  const remove: SourceRootRemovalModel["remove"] = async (confirmed) => {
    if (confirmed.id !== sourceId) return { ok: false, reason: "changed" };
    if (busy || mutating())
      return {
        ok: false,
        reason: "rejected",
        error: sourceError("requestRunning"),
      };
    try {
      await deletion.mutateAsync(confirmed);
      return { ok: true };
    } catch (reason) {
      return { ok: false, reason: "rejected", error: message(reason) };
    }
  };

  return {
    view: "detail",
    detail: "root",
    locale,
    headingId: "source-title",
    heading: {
      title: root ? root.display_name : t("sourceTitle"),
      path: root?.configured_path,
      headingId: "source-title",
      sourcesHref: "#/sources",
      incomingHref:
        root?.status === "available" ? "#/incoming-groups" : undefined,
    },
    feedback: {
      requestRunning: Boolean(root) && (reading || deleting),
      loading: !root && !error,
      error: error ? renderSourceError(message(error), locale) : undefined,
      retryDisabled: saving,
      onRetry: () => void rootQuery.refetch(),
    },
    scan: scanModel,
    inventory: root
      ? {
          useModel: useSourceLocationsModel.bind(null, {
            sourceId,
            root,
            refreshToken: rootQuery.dataUpdatedAt,
          }),
          props: {},
        }
      : undefined,
    overview: root
      ? {
          titleId: "source-summary-title",
          name: root.display_name,
          path: root.configured_path,
          mode: root.processing_mode,
          availability: root.status,
          availabilityNote:
            root.status === "unavailable" ? root.safe_error : undefined,
          lastSuccessfulScanAt: root.last_successful_scan_at,
          inventory: sourceInventoryFacts(root),
        }
      : undefined,
    settings: root
      ? {
          name: root.display_name,
          path: root.configured_path,
          mode: root.processing_mode,
          browse: browseServerDirectory,
          disabled: deleting || (saving && !settings.isPending),
          update,
        }
      : undefined,
    removal: root
      ? {
          snapshot: {
            id: sourceId,
            path: root.configured_path,
            locationCount: root.location_count,
          },
          busy,
          remove,
        }
      : undefined,
  };
}
