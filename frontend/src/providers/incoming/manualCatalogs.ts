import { useGetCatalogPolicies } from "../../api/generated/client";
import type { CatalogPolicy } from "../../api/generated/client.schemas";
import { editionCatalogs } from "../editionSearch";

function activePolicies(items: CatalogPolicy[] | null): {
  catalogs: string[];
  key: string;
} {
  const policies = editionCatalogs.flatMap(({ code }) =>
    (items ?? []).filter((item) => item.enabled && item.code === code),
  );
  return {
    catalogs: policies.map(({ code }) => code),
    key: JSON.stringify(policies.map(({ code, priority }) => [code, priority])),
  };
}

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
    policies.data?.status === 200 && !failed ? policies.data.data : null;
  return {
    ...activePolicies(items),
    failed,
    retry: policies.refetch,
    async refresh() {
      const result = await policies.refetch({ cancelRefetch: false });
      if (result.isError || result.data?.status !== 200)
        throw new Error("Cannot read catalog policies");
      return activePolicies(result.data.data);
    },
  };
}
