import { useState } from "react";
import type {
  LibraryModelReader,
  LibraryModelSource,
} from "../libraryModelSource";
import {
  type ReleaseMetadataEditorModel,
  ReleaseMetadataEditorView,
} from "./ReleaseMetadataEditorView";

export type ReleaseMetadataEditorSource = LibraryModelSource<
  ReleaseMetadataEditorModel,
  [editing: boolean]
>;

function ReadReleaseMetadataEditor({
  useModel,
  visible,
}: Pick<
  LibraryModelReader<ReleaseMetadataEditorModel, [boolean]>,
  "useModel"
> & {
  visible: boolean;
}) {
  // Keep the mode and draft alive, but unmount the view and its pending focus.
  const [editing, setEditing] = useState(false);
  const model = useModel(editing);
  return visible && model ? (
    <ReleaseMetadataEditorView
      {...model}
      editing={editing}
      onEditingChange={setEditing}
    />
  ) : null;
}

export function ReleaseMetadataEditorOutlet({
  source,
  visible = true,
}: {
  source: ReleaseMetadataEditorSource;
  visible?: boolean;
}) {
  if ("useModel" in source)
    return (
      <ReadReleaseMetadataEditor
        key={source.key}
        useModel={source.useModel}
        visible={visible}
      />
    );
  return (
    <ReadReleaseMetadataEditor useModel={() => source} visible={visible} />
  );
}
