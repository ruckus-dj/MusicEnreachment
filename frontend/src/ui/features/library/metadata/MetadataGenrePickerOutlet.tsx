import type { ComponentProps } from "react";
import { GenrePicker } from "../GenrePicker";
import type {
  LibraryModelReader,
  LibraryModelSource,
} from "../libraryModelSource";

type MetadataGenrePickerModel = ComponentProps<typeof GenrePicker>;

export type MetadataGenrePickerSource =
  LibraryModelSource<MetadataGenrePickerModel>;

function ReadGenrePicker({
  useModel,
}: Pick<LibraryModelReader<MetadataGenrePickerModel>, "useModel">) {
  const model = useModel();
  return model ? <GenrePicker {...model} /> : null;
}

export function MetadataGenrePickerOutlet({
  source,
}: {
  source: MetadataGenrePickerSource;
}) {
  return "useModel" in source ? (
    <ReadGenrePicker key={source.key} useModel={source.useModel} />
  ) : (
    <GenrePicker {...source} />
  );
}
