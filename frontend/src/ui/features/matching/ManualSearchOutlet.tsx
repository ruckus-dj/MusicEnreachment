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
  "locale" | "compact" | "suggestedQuery"
> & {
  observers?: readonly IncomingObserver[];
};

export type ManualSearchSource =
  | ManualSearchModel
  | MountedIncomingModel<ManualSearchModel>
  | MatchingSearchController;

type SearchPresentation = Pick<
  ManualSearchViewProps,
  "locale" | "compact" | "suggestedQuery"
>;

type MatchingSearchController = {
  searchData: Pick<MatchingWorkspaceData, "initialSearchLimit" | "search">;
  selectedItem: ManualSearchSelection | null;
  onSelect: (selection: ManualSearchSelection) => boolean;
};

function MatchingSearchContent({
  searchData,
  selectedItem,
  onSelect,
  ...presentation
}: MatchingSearchController & SearchPresentation) {
  const model = useMatchingSearch(
    { ...searchData, locale: presentation.locale },
    selectedItem,
    onSelect,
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
  ...presentation
}: { source: ManualSearchSource } & SearchPresentation) {
  if ("searchData" in source)
    return <MatchingSearchContent {...source} {...presentation} />;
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
