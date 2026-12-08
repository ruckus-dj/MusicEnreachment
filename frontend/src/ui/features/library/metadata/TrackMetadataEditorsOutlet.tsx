import type {
  LibraryModelReader,
  LibraryModelSource,
} from "../libraryModelSource";
import {
  TrackMetadataEditorsView,
  type TrackMetadataEditorsViewProps,
} from "./TrackMetadataEditorsView";

export type TrackMetadataEditorsModel = Omit<
  TrackMetadataEditorsViewProps,
  "recordingSupplement" | "positionSupplement"
>;
export type TrackMetadataEditorsSource =
  LibraryModelSource<TrackMetadataEditorsModel>;

type ViewOptions = Pick<
  TrackMetadataEditorsViewProps,
  "locale" | "recordingSupplement" | "positionSupplement"
>;

function EditorGroup({
  model,
  locale,
  ...supplements
}: ViewOptions & { model: TrackMetadataEditorsModel }) {
  return (
    <TrackMetadataEditorsView
      {...model}
      {...supplements}
      locale={locale ?? model.locale}
    />
  );
}

function ReadEditorGroup({
  useModel,
  ...options
}: ViewOptions &
  Pick<LibraryModelReader<TrackMetadataEditorsModel>, "useModel">) {
  const model = useModel();
  return model ? <EditorGroup {...options} model={model} /> : null;
}

export function TrackMetadataEditorsOutlet({
  source,
  ...options
}: ViewOptions & { source: TrackMetadataEditorsSource }) {
  return "useModel" in source ? (
    <ReadEditorGroup {...options} key={source.key} useModel={source.useModel} />
  ) : (
    <EditorGroup {...options} model={source} />
  );
}
