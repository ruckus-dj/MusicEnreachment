import type { ComponentProps } from "react";
import { ContextPublicationPreviewView } from "./ContextPublicationPreviewView";

/**
 * Pure publication preview panel model owned by a host controller. The model is
 * exactly the existing view contract, so a host never supplies arbitrary JSX
 * as its payload.
 */
export type ContextPublicationPreviewModel = ComponentProps<
  typeof ContextPublicationPreviewView
>;

/** Workflow modes stay owned by the view module; hosts import them here. */
export type {
  ContextPublicationPreviewDialogControl,
  ContextPublicationPreviewMode,
  ContextPublicationPreviewWorkflow,
} from "./ContextPublicationPreviewView";

/**
 * The controller runs only while the contextual preview slot is mounted.
 * Keep the key stable as arguments change, and change it when the position or
 * the hook implementation changes.
 */
type MountedContextPublicationPreview = {
  key: string;
  useModel: () => ContextPublicationPreviewModel | null;
};

/** Pure panel data, or a host hook bound to its arguments. */
export type ContextPublicationPreviewSource =
  | ContextPublicationPreviewModel
  | MountedContextPublicationPreview;

function MountedPreview({
  useModel,
}: Pick<MountedContextPublicationPreview, "useModel">) {
  const model = useModel();
  return model ? <ContextPublicationPreviewView {...model} /> : null;
}

/** The contextual preview slot: pure model data or a host-owned controller. */
export function ContextPublicationPreviewOutlet({
  source,
}: {
  source: ContextPublicationPreviewSource;
}) {
  if ("useModel" in source) {
    return <MountedPreview key={source.key} useModel={source.useModel} />;
  }
  return <ContextPublicationPreviewView {...source} />;
}
