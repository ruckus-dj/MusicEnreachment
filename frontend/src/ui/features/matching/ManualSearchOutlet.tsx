import type { MountedIncomingModel } from "../incoming/IncomingModelSource";
import {
  type IncomingObserver,
  IncomingObservers,
} from "../incoming/IncomingObservers";
import { ManualSearchView } from "./ManualSearchView";
import type {
  ManualSearchSelection,
  ManualSearchViewProps,
} from "./manualSearchContract";
import type { MatchingWorkspaceData } from "./matchingWorkspaceData";
import { useMatchingSearch } from "./useMatchingSearch";

/** Search presentation data; the portable shell supplies the locale. */
export type ManualSearchModel = Omit<
  ManualSearchViewProps,
  "locale" | "compact" | "actions"
> & {
  observers?: readonly IncomingObserver[];
};

export type ManualSearchSource =
  | ManualSearchModel
  | MountedIncomingModel<ManualSearchModel>
  | MatchingSearchController;

type SearchPresentation = Pick<
  ManualSearchViewProps,
  "locale" | "compact" | "actions"
>;

type SearchSuggestion = { suggestedQuery?: string };

type MatchingSearchController = {
  searchData: Pick<
    MatchingWorkspaceData,
    "initialSearchLimit" | "search" | "catalogs"
  >;
  selectedItem: ManualSearchSelection | null;
  onSelect: (selection: ManualSearchSelection) => boolean;
};

function MatchingSearchContent({
  searchData,
  selectedItem,
  onSelect,
  suggestedQuery,
  ...presentation
}: MatchingSearchController & SearchPresentation & SearchSuggestion) {
  const model = useMatchingSearch(
    { ...searchData, locale: presentation.locale },
    selectedItem,
    onSelect,
    suggestedQuery,
  );
  return <ManualSearchContent model={model} {...presentation} />;
}

function ManualSearchContent({
  model: { observers, ...model },
  ...presentation
}: { model: ManualSearchModel } & SearchPresentation) {
  return (
    <>
      <IncomingObservers observers={observers} />
      <ManualSearchView {...model} {...presentation} />
    </>
  );
}

function MountedManualSearchView({
  useModel,
  ...presentation
}: MountedIncomingModel<ManualSearchModel> & SearchPresentation) {
  const model = useModel();
  return <ManualSearchContent model={model} {...presentation} />;
}

export function ManualSearchOutlet({
  source,
  suggestedQuery,
  ...presentation
}: { source: ManualSearchSource } & SearchPresentation & SearchSuggestion) {
  if ("searchData" in source)
    return (
      <MatchingSearchContent
        key={JSON.stringify(source.searchData.catalogs)}
        {...source}
        {...presentation}
        suggestedQuery={suggestedQuery}
      />
    );
  if ("useModel" in source)
    return (
      <MountedManualSearchView
        key={source.key}
        useModel={source.useModel}
        {...presentation}
      />
    );
  return <ManualSearchContent model={source} {...presentation} />;
}
