import { createContext, type ReactNode, useContext } from "react";
import type { GenreMetadataOwner } from "../library/GenreMetadataEditorView";
import {
  GenrePicker,
  type GenrePickerCatalog,
  type GenreReference,
} from "../library/GenrePicker";
import { genreMessages } from "../library/genreMessages";
import type { LocalReleaseGenre } from "./localReleaseFormModel";

type LocalReleaseGenreFieldProps = {
  locale: "ru" | "en";
  value: readonly LocalReleaseGenre[];
  onChange: (next: LocalReleaseGenre[]) => void;
  disabled?: boolean;
};

/**
 * Optional host projection for stored draft rows. The demo host uses it to
 * resolve fallback catalog labels and to preserve exact stored values when
 * another genre is toggled; live keeps the unprojected picker behavior.
 */
export type LocalReleaseGenreSelectionAdapter = {
  display?: (value: readonly LocalReleaseGenre[]) => GenreReference[];
  adapt?: (
    next: readonly GenreReference[],
    current: readonly LocalReleaseGenre[],
  ) => LocalReleaseGenre[];
};

export type LocalReleaseGenreCatalogModel = {
  catalog: GenrePickerCatalog;
  selection?: LocalReleaseGenreSelectionAdapter;
};

const LocalReleaseGenreCatalogContext =
  createContext<LocalReleaseGenreCatalogModel | null>(null);

export function LocalReleaseGenreCatalogContent({
  useModel,
  children,
}: {
  useModel: () => LocalReleaseGenreCatalogModel;
  children: ReactNode;
}) {
  const model = useModel();
  return (
    <LocalReleaseGenreCatalogBinder {...model}>
      {children}
    </LocalReleaseGenreCatalogBinder>
  );
}

/** Binds one genre catalog lifetime to the portable genre leaf below. */
function LocalReleaseGenreCatalogBinder({
  catalog,
  selection,
  children,
}: {
  catalog: GenrePickerCatalog;
  selection?: LocalReleaseGenreSelectionAdapter;
  children: ReactNode;
}) {
  return (
    <LocalReleaseGenreCatalogContext.Provider value={{ catalog, selection }}>
      {children}
    </LocalReleaseGenreCatalogContext.Provider>
  );
}

/**
 * Shared Local release genre leaf. The catalog and its actions come from the
 * mounted host provider; this view keeps the canonical genre label for the
 * requested owner.
 */
export function LocalReleaseGenreCatalogOutlet({
  locale,
  owner = "release",
  value,
  onChange,
  disabled,
}: LocalReleaseGenreFieldProps & { owner?: GenreMetadataOwner }) {
  const binding = useContext(LocalReleaseGenreCatalogContext);
  if (!binding) throw new Error("missing Local release genre catalog");
  const copy = genreMessages[locale];
  const displayed = binding.selection?.display
    ? binding.selection.display(value)
    : value;
  const adapt = binding.selection?.adapt;
  const change = adapt
    ? (next: GenreReference[]) => onChange(adapt(next, value))
    : onChange;
  return (
    <GenrePicker
      {...binding.catalog}
      value={[...displayed]}
      onChange={change}
      editing
      label={copy.label[owner]}
      copy={copy}
      disabled={Boolean(disabled)}
    />
  );
}
