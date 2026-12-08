import { useState } from "react";
import type {
  LibraryModelReader,
  LibraryModelSource,
} from "../libraryModelSource";
import {
  type MetadataEditorModel,
  MetadataEditorView,
} from "../MetadataEditorView";

export type LibraryPositionMetadataEditorSource = LibraryModelSource<
  MetadataEditorModel,
  [editing: boolean]
>;

function ReadPositionMetadataEditor({
  useModel,
}: Pick<LibraryModelReader<MetadataEditorModel, [boolean]>, "useModel">) {
  const [editing, setEditing] = useState(false);
  const model = useModel(editing);
  return model ? (
    <MetadataEditorView
      {...model}
      editing={editing}
      onEditingChange={setEditing}
    />
  ) : null;
}

export function LibraryPositionMetadataEditorOutlet({
  source,
}: {
  source: LibraryPositionMetadataEditorSource;
}) {
  return "useModel" in source ? (
    <ReadPositionMetadataEditor key={source.key} useModel={source.useModel} />
  ) : (
    <ReadPositionMetadataEditor useModel={() => source} />
  );
}
