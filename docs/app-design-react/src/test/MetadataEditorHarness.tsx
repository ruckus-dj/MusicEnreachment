import { useState } from "react";
import {
  type MetadataEditorProps,
  useMetadataEditorProvider,
} from "../demo/providers/library/metadata/useMetadataEditorProvider";
import { MetadataEditorView } from "../ui/features/library/MetadataEditorView";

/**
 * Test-only renderer that also supports the externally controlled mode.
 */
export function MetadataEditorHarness(props: MetadataEditorProps) {
  const [editing, setEditing] = useState(false);
  const view = useMetadataEditorProvider(props, editing);
  return (
    <MetadataEditorView
      {...view}
      editing={props.editing ?? editing}
      onEditingChange={setEditing}
    />
  );
}
