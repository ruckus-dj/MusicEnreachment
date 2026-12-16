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

type PreparationPresentation = Pick<
  ManualReleasePreparationViewProps,
  "locale"
> & {
  compact?: boolean;
};

function MatchingPreparationContent({
  compact,
  ...props
}: MatchingPreparationController & PreparationPresentation) {
  const model = useMatchingPreparation(props);
  return (
    <ManualReleasePreparationContent
      model={model}
      locale={props.locale}
      compact={compact}
    />
  );
}

function ManualReleasePreparationContent({
  model: { observers, ...model },
  ...presentation
}: { model: ManualReleasePreparationModel } & PreparationPresentation) {
  return (
    <>
      <IncomingObservers observers={observers} />
      <ManualReleasePreparationView {...model} {...presentation} />
    </>
  );
}

function MountedManualReleasePreparationView({
  useModel,
  ...presentation
}: MountedIncomingModel<ManualReleasePreparationModel> &
  PreparationPresentation) {
  const model = useModel();
  return <ManualReleasePreparationContent model={model} {...presentation} />;
}

export function ManualReleasePreparationOutlet({
  source,
  ...presentation
}: { source: ManualReleasePreparationSource } & PreparationPresentation) {
  if ("prepare" in source) {
    const { key, ...controller } = source;
    return (
      <MatchingPreparationContent key={key} {...controller} {...presentation} />
    );
  }
  if ("useModel" in source)
    return (
      <MountedManualReleasePreparationView
        key={source.key}
        useModel={source.useModel}
        {...presentation}
      />
    );
  return <ManualReleasePreparationContent model={source} {...presentation} />;
}
