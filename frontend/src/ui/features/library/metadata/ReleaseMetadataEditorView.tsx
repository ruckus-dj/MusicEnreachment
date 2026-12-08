import {
  type MetadataEditorModel,
  MetadataEditorView,
  type MetadataEditorViewProps,
} from "../MetadataEditorView";
import {
  type MetadataProviderLink,
  MetadataProviderLinks,
} from "./MetadataProviderLinks";

export type ReleaseMetadataEditorModel = {
  editor: MetadataEditorModel;
  providerLinks?: readonly MetadataProviderLink[];
};

type ReleaseMetadataEditorViewProps = ReleaseMetadataEditorModel &
  Pick<MetadataEditorViewProps, "editing" | "onEditingChange">;

export function ReleaseMetadataEditorView({
  editor,
  providerLinks,
  editing,
  onEditingChange,
}: ReleaseMetadataEditorViewProps) {
  return (
    <div className="grid min-w-0 gap-3">
      <MetadataEditorView
        {...editor}
        editing={editing}
        onEditingChange={onEditingChange}
      />
      <MetadataProviderLinks locale={editor.locale} links={providerLinks} />
    </div>
  );
}
