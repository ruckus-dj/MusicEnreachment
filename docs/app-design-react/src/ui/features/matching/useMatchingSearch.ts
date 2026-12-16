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
    initialSearchLimit,
  }: Pick<MatchingWorkspaceData, "locale" | "search" | "initialSearchLimit">,
  selectedItem: ManualSearchSelection | null,
  onSelect: (selection: ManualSearchSelection) => boolean,
  suggestedQuery = "",
): ManualSearchModel {
  const [draft, setDraft] = useState<string>();
  const query = draft ?? suggestedQuery;
  const [limit, setLimit] = useState(String(initialSearchLimit));
  const [result, setResult] = useState<MatchingSearchResult>();
  const [pending, setPending] = useState(false);
  const [searchError, setSearchError] = useState(false);
  const [selectionError, setSelectionError] = useState(false);

  function read(offset: number) {
    try {
      setResult(
        search({ query: query.trim(), limit: limitValue(limit), offset }),
      );
    } catch {
      setResult(undefined);
      setSearchError(true);
    }
  }

  async function submit() {
    if (!query.trim() || !limitValue(limit) || pending) return;
    // Keep a submitted suggestion paired with its results when the file changes.
    setDraft(query);
    setPending(true);
    setResult(undefined);
    setSearchError(false);
    setSelectionError(false);
    await Promise.resolve();
    read(0);
    setPending(false);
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
    results: result,
    errors: [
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
    onSearch: () => void submit(),
    onSelectItem: (selection) => {
      if (
        result?.items.some(
          ({ id, provider }) =>
            id === selection.id && provider === selection.provider,
        )
      )
        setSelectionError(!onSelect(selection));
    },
    onPrevious: () => read(Math.max(0, offset - limitValue(limit))),
    onNext: () => read(offset + limitValue(limit)),
  };
}
