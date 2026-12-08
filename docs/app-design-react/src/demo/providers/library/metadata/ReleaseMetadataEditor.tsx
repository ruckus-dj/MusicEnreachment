import type { ReleaseMetadataEditorModel } from "../../../../ui/features/library/metadata/ReleaseMetadataEditorView";
import { useMetadataEditorProvider } from "./useMetadataEditorProvider";
import {
  type ReleaseMetadataEditorProps,
  useReleaseMetadataEditorDemoProvider,
} from "./useReleaseMetadataEditorDemoProvider";

export function useDemoReleaseMetadataEditorModel(
  props: ReleaseMetadataEditorProps,
  editing: boolean,
): ReleaseMetadataEditorModel {
  const { editor, providerLinks } = useReleaseMetadataEditorDemoProvider(props);
  const editorView = useMetadataEditorProvider(editor, editing);
  return { editor: editorView, providerLinks };
}
