import { useGetCatalogPolicies } from "../../api/generated/client";

// Both search and explicit preparation observe the same policy query.
export function useManualCatalogs(enabled = true) {
  const policies = useGetCatalogPolicies({
    query: { enabled, retry: false },
    fetch: { cache: "no-store" },
  });
  const failed =
    policies.isError ||
    (policies.data !== undefined && policies.data.status !== 200);
  const items =
    policies.data?.status === 200 && !failed ? (policies.data.data ?? []) : [];
  const catalogs = ["Local", "MusicBrainz"].filter((name) =>
    items.some((item) => item.enabled && item.code === name.toLowerCase()),
  );
  return { catalogs, failed, retry: policies.refetch };
}
