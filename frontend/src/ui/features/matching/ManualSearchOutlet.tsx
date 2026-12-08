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
export type ManualSearchModel = Omit<ManualSearchViewProps, "locale"> & {
  observers?: readonly IncomingObserver[];
};

export type ManualSearchSource =
  | ManualSearchModel
  | MountedIncomingModel<ManualSearchModel>
  | MatchingSearchController;

type SearchLocale = Pick<ManualSearchViewProps, "locale">;

type MatchingSearchController = {
  searchData: Pick<MatchingWorkspaceData, "initialSearchLimit" | "search">;
  selectedItem: ManualSearchSelection | null;
  onSelect: (selection: ManualSearchSelection) => boolean;
};

function MatchingSearchContent({
  locale,
  searchData,
  selectedItem,
  onSelect,
}: MatchingSearchController & SearchLocale) {
  const model = useMatchingSearch(
    { ...searchData, locale },
    selectedItem,
    onSelect,
  );
  return <ManualSearchContent model={model} locale={locale} />;
}

function ManualSearchContent({
  model: { observers, ...model },
  locale,
}: { model: ManualSearchModel } & SearchLocale) {
  return (
    <>
      <IncomingObservers observers={observers} />
      <ManualSearchView {...model} locale={locale} />
    </>
  );
}

function MountedManualSearchView({
  useModel,
  locale,
}: MountedIncomingModel<ManualSearchModel> & SearchLocale) {
  const model = useModel();
  return <ManualSearchContent model={model} locale={locale} />;
}

export function ManualSearchOutlet({
  source,
  locale,
}: { source: ManualSearchSource } & SearchLocale) {
  if ("searchData" in source)
    return <MatchingSearchContent {...source} locale={locale} />;
  if ("useModel" in source)
    return (
      <MountedManualSearchView
        key={source.key}
        useModel={source.useModel}
        locale={locale}
      />
    );
  return <ManualSearchContent model={source} locale={locale} />;
}
