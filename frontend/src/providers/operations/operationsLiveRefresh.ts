import type { QueryClient, QueryKey } from "@tanstack/react-query";
import { useEffect, useEffectEvent } from "react";
import { subscribeToOperationsDashboard } from "../../api/client/operations";

const BATCH_MS = 250;

function batchRefresh(refresh: () => Promise<void>) {
  let timer: ReturnType<typeof setTimeout> | undefined;
  let refreshing = false;
  let dirty = false;
  let closed = false;

  function schedule() {
    if (closed || refreshing || timer !== undefined || !dirty) return;
    // Keep the first deadline under a burst; a continuous stream must not
    // postpone refresh indefinitely.
    timer = setTimeout(() => {
      timer = undefined;
      dirty = false;
      refreshing = true;
      void refresh().finally(() => {
        refreshing = false;
        schedule();
      });
    }, BATCH_MS);
  }

  return {
    wake() {
      dirty = true;
      schedule();
    },
    close() {
      closed = true;
      if (timer !== undefined) clearTimeout(timer);
    },
  };
}

async function refreshActiveSnapshot(client: QueryClient, queryKey: QueryKey) {
  const filters = { queryKey, exact: true, type: "active" } as const;
  const options = { cancelRefetch: false };
  if (client.getQueryState(queryKey)?.fetchStatus === "fetching") {
    // Let the older read finish. It may have started before the wake-up, so
    // joining it does not replace the fresh read.
    await client.refetchQueries(filters, options);
  }
  await client.refetchQueries(filters, options);
}

export function useOperationsLiveRefresh(
  queryClient: QueryClient,
  operationsKey: QueryKey,
  pipelineKey: QueryKey,
) {
  const refreshOperations = useEffectEvent(() =>
    refreshActiveSnapshot(queryClient, operationsKey),
  );
  const refreshPipeline = useEffectEvent(() =>
    refreshActiveSnapshot(queryClient, pipelineKey),
  );

  useEffect(() => {
    const operations = batchRefresh(() => refreshOperations());
    const pipeline = batchRefresh(() => refreshPipeline());
    // Both views depend on live operation delivery and publication evidence.
    // A cover or dependency can recover without changing the original row.
    function wake() {
      operations.wake();
      pipeline.wake();
    }
    const unsubscribe = subscribeToOperationsDashboard({
      connected: wake,
      operationsChanged: wake,
      pipelineChanged: wake,
      releaseChanged: wake,
    });
    return () => {
      unsubscribe();
      operations.close();
      pipeline.close();
    };
  }, []);
}
