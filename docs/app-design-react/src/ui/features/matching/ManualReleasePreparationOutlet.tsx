import type { MountedIncomingModel } from "../incoming/IncomingModelSource";
import {
  type IncomingObserver,
  IncomingObservers,
} from "../incoming/IncomingObservers";
import { ManualReleasePreparationView } from "./ManualReleasePreparationView";
import type { ManualReleasePreparationViewProps } from "./manualReleasePreparationContract";
import {
  type MatchingPreparationController,
  useMatchingPreparation,
} from "./useMatchingPreparation";

/** Preparation presentation data; the portable shell supplies the locale. */
export type ManualReleasePreparationModel = Omit<
  ManualReleasePreparationViewProps,
  "locale"
> & {
  observers?: readonly IncomingObserver[];
};

export type ManualReleasePreparationSource =
  | ManualReleasePreparationModel
  | MountedIncomingModel<ManualReleasePreparationModel>
  | (Omit<MatchingPreparationController, "locale"> & { key: string });

type PreparationLocale = Pick<ManualReleasePreparationViewProps, "locale">;

function MatchingPreparationContent(props: MatchingPreparationController) {
  const model = useMatchingPreparation(props);
  return (
    <ManualReleasePreparationContent model={model} locale={props.locale} />
  );
}

function ManualReleasePreparationContent({
  model: { observers, ...model },
  locale,
}: { model: ManualReleasePreparationModel } & PreparationLocale) {
  return (
    <>
      <IncomingObservers observers={observers} />
      <ManualReleasePreparationView {...model} locale={locale} />
    </>
  );
}

function MountedManualReleasePreparationView({
  useModel,
  locale,
}: MountedIncomingModel<ManualReleasePreparationModel> & PreparationLocale) {
  const model = useModel();
  return <ManualReleasePreparationContent model={model} locale={locale} />;
}

export function ManualReleasePreparationOutlet({
  source,
  locale,
}: { source: ManualReleasePreparationSource } & PreparationLocale) {
  if ("prepare" in source) {
    const { key, ...controller } = source;
    return (
      <MatchingPreparationContent key={key} {...controller} locale={locale} />
    );
  }
  if ("useModel" in source)
    return (
      <MountedManualReleasePreparationView
        key={source.key}
        useModel={source.useModel}
        locale={locale}
      />
    );
  return <ManualReleasePreparationContent model={source} locale={locale} />;
}
