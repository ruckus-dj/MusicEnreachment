import { useState } from "react";
import type { ManualSearchModel } from "./ManualSearchOutlet";
import {
  type ManualSearchSelection,
  manualSearchMessage,
} from "./manualSearchContract";
import type {
  MatchingSearchResult,
  MatchingWorkspaceData,
} from "./matchingWorkspaceData";

function limitValue(limit: string) {
  const value = Number(limit);
  return Number.isInteger(value) && value >= 1 && value <= 100 ? value : 0;
}

export function useMatchingSearch(
  {
    locale,
    search,
    catalogs,
    initialSearchLimit,
  }: Pick<
    MatchingWorkspaceData,
    "locale" | "catalogs" | "search" | "initialSearchLimit"
  >,
  selectedItem: ManualSearchSelection | null,
  onSelect: (selection: ManualSearchSelection) => boolean,
  suggestedQuery = "",
): ManualSearchModel {
  const [catalog, setCatalog] = useState("");
  const [draft, setDraft] = useState<string>();
  const query = draft ?? suggestedQuery;
  const [limit, setLimit] = useState(String(initialSearchLimit));
  const [result, setResult] = useState<MatchingSearchResult>();
  const [pending, setPending] = useState(false);
  const [searchError, setSearchError] = useState(false);
  const [selectionError, setSelectionError] = useState(false);

  async function read(offset: number) {
    if (!catalogs.length || !query.trim() || !limitValue(limit) || pending)
      return;
    setDraft(query);
    setPending(true);
    setResult(undefined);
    setSearchError(false);
    setSelectionError(false);
    try {
      setResult(
        await search({
          catalog: catalog || undefined,
          query: query.trim(),
          limit: limitValue(limit),
          offset,
        }),
      );
    } catch {
      setResult(undefined);
      setSearchError(true);
    } finally {
      setPending(false);
    }
  }

  function resetResults() {
    setResult(undefined);
    setSearchError(false);
    setSelectionError(false);
  }

  const offset = result?.offset ?? 0;
  return {
    query,
    limit,
    offset,
    pending,
    catalogs,
    catalog,
    disabled: !catalogs.length,
    onCatalogChange: (value) => {
      setCatalog(value);
      resetResults();
    },
    results:
      result?.invalidLink || (result?.unavailable?.length && !result.count)
        ? undefined
        : result,
    errors: [
      ...(result?.unavailable ?? []).map((provider) => ({
        id: `offline-${provider}`,
        message: manualSearchMessage(locale, "offline", { provider }),
        onRetry: () => void read(0),
      })),
      ...(result?.invalidLink
        ? [{ id: "url", message: manualSearchMessage(locale, "invalidLink") }]
        : []),
      ...(searchError
        ? [
            {
              id: "search",
              message: manualSearchMessage(locale, "searchFailed"),
            },
          ]
        : []),
      ...(selectionError
        ? [
            {
              id: "prepare",
              message: manualSearchMessage(locale, "prepareFailed"),
            },
          ]
        : []),
    ],
    selectedItem,
    onQueryChange: (value) => {
      setDraft(value);
      resetResults();
    },
    onLimitChange: (value) => {
      setLimit(value);
      resetResults();
    },
    onSearch: () => void read(0),
    onSelectItem: (selection) => {
      if (
        result?.items.some(
          ({ id, provider }) =>
            id === selection.id && provider === selection.provider,
        )
      )
        setSelectionError(!onSelect(selection));
    },
    onPrevious: () => void read(Math.max(0, offset - limitValue(limit))),
    onNext: () => void read(offset + limitValue(limit)),
  };
}
