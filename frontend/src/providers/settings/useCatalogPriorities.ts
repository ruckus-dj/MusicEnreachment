import { QueryClientContext } from "@tanstack/react-query";
import { useCallback, useContext, useEffect, useRef, useState } from "react";
import { createUUID } from "../../api/client/uuid";
import {
  confirmCatalogPriorities,
  getCatalogPolicies,
  getGetCatalogPoliciesQueryKey,
  previewCatalogPriorities,
  updateCatalogPolicies,
} from "../../api/generated/client";
import type {
  BoundMetadataEdition,
  CatalogPolicy,
  CatalogPreference,
  CatalogPriorityAlbum,
} from "../../api/generated/client.schemas";
import type {
  PriorityRow,
  ProviderOrderModel,
} from "../../ui/features/settings/ProviderOrder";

type Preview = {
  token: string;
  rows: PriorityRow[];
  stale: boolean;
  requestId?: string;
};

function catalogName(code: string) {
  if (code === "musicbrainz") return "MusicBrainz";
  if (code === "local") return "Local";
  return code;
}

function edition(item?: BoundMetadataEdition) {
  if (!item) return undefined;
  return {
    title: item.title,
    provider: catalogName(item.code),
  };
}

function row(album: CatalogPriorityAlbum): PriorityRow {
  return {
    id: album.release_id,
    reason: album.reason,
    pinned: album.pinned_positions,
    current: edition(album.current),
    proposed: edition(album.proposed),
    coverage: album.coverage,
  };
}

export function useCatalogPriorities(
  enabled: boolean,
  disabled: boolean,
): ProviderOrderModel {
  const queryClient = useContext(QueryClientContext);
  const [policies, setPolicies] = useState<CatalogPolicy[]>([]);
  const [error, setError] = useState<ProviderOrderModel["error"]>();
  const [preview, setPreview] = useState<Preview>();
  const [applied, setApplied] = useState<number>();
  const [pending, setPending] = useState(false);
  const running = useRef(false);

  const refresh = useCallback(
    async (notice?: ProviderOrderModel["error"], signal?: AbortSignal) => {
      try {
        const response = await getCatalogPolicies({
          signal,
          cache: "no-store",
        });
        if (signal?.aborted) return;
        if (response.status === 200 && response.data?.length) {
          setPolicies(response.data);
          setError(notice);
          return;
        }
      } catch {
        if (signal?.aborted) return;
      }
      setPolicies([]);
      setError("load");
    },
    [],
  );

  useEffect(() => {
    if (!enabled) return;
    const controller = new AbortController();
    void refresh(undefined, controller.signal);
    return () => controller.abort();
  }, [enabled, refresh]);

  const busy = disabled || pending || !enabled || (!policies.length && !error);

  function cancel() {
    setPreview(undefined);
    setApplied(undefined);
    setError(undefined);
  }

  async function run(action: () => Promise<void>) {
    if (busy || running.current) return;
    running.current = true;
    setPending(true);
    setError(undefined);
    try {
      await action();
    } finally {
      running.current = false;
      setPending(false);
    }
  }

  function save(desired: CatalogPreference[]) {
    void run(async () => {
      cancel();
      const response = await updateCatalogPolicies({
        expected: policies,
        desired,
      }).catch(() => undefined);
      // Manual search must not reuse policies from before a possibly committed PUT.
      void queryClient?.resetQueries({
        queryKey: getGetCatalogPoliciesQueryKey(),
        exact: true,
      });
      if (!response || response.status >= 500) await refresh("unconfirmed");
      else if (response.status === 409) await refresh("changed");
      else await refresh(response.status === 204 ? undefined : "save");
    });
  }

  function calculate() {
    void run(async () => {
      cancel();
      try {
        const response = await previewCatalogPriorities({ cache: "no-store" });
        if (response.status === 200) {
          setPreview({
            token: response.data.token,
            rows: (response.data.albums ?? []).map(row),
            stale: false,
          });
          return;
        }
        setError("preview");
      } catch {
        setError("preview");
      }
    });
  }

  function apply() {
    if (
      !preview ||
      preview.stale ||
      !preview.rows.some((item) => item.reason === "change")
    )
      return;
    void run(async () => {
      const requestId = preview.requestId ?? createUUID();
      try {
        const response = await confirmCatalogPriorities({
          token: preview.token,
          request_id: requestId,
        });
        if (response.status === 200) {
          setApplied(response.data.applied);
          setPreview(undefined);
          return;
        }
        if (response.status === 409) {
          await refresh("conflict");
          setPreview({ ...preview, stale: true, requestId: undefined });
          return;
        }
        setError(
          response.status === 503 && error !== "unknown" ? "busy" : "unknown",
        );
      } catch {
        setError("unknown");
      }
      // The server can replay the receipt only for this exact intent.
      setPreview({ ...preview, requestId });
    });
  }

  const preferences = policies.map(({ code, enabled }) => ({ code, enabled }));
  return {
    busy,
    error,
    retry: error === "load" ? () => void run(() => refresh()) : undefined,
    groups: policies.length
      ? [
          {
            category: "catalogs",
            providers: policies.map((policy, index) => ({
              name: catalogName(policy.code),
              enabled: policy.enabled,
              toggle: (enabled) => {
                if (policy.enabled !== enabled) {
                  save(
                    preferences.map((item, i) =>
                      i === index ? { ...item, enabled } : item,
                    ),
                  );
                }
              },
              move: (target) => {
                if (target === index || !policies[target]) return;
                const desired = preferences.slice();
                desired.splice(target, 0, ...desired.splice(index, 1));
                save(desired);
              },
            })),
          },
        ]
      : [],
    library: policies.length
      ? { preview, applied, calculate, apply, cancel }
      : undefined,
  };
}
