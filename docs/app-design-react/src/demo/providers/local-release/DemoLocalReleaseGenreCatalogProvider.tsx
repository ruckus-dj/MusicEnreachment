import type {
  LocalReleaseGenreCatalogModel,
  LocalReleaseGenreSelectionAdapter,
} from "../../../ui/features/local-release/LocalReleaseGenreCatalogOutlet";
import { resolveCatalogGenreName } from "../genres/catalogue";
import { useGenrePickerDemoProvider } from "../library/metadata/useGenrePickerDemoProvider";

type DemoLocalReleaseGenreLoad = {
  loaded: boolean;
  onLoad?: () => void | Promise<void>;
};

const selection: LocalReleaseGenreSelectionAdapter = {
  display: (value) =>
    value.map((item) => {
      const name = resolveCatalogGenreName(item);
      return { id: item.id, name, source_name: name };
    }),
  adapt: (next, current) => {
    const currentById = new Map(current.map((item) => [item.id, item]));
    return next.map(
      (item) =>
        currentById.get(item.id) ?? {
          id: item.id,
          name: item.name,
          source_name: item.source_name,
        },
    );
  },
};

/**
 * Demo data provider for the incoming Local release genre editor. It is mounted
 * with the portable edit form, so the fixture picker's query state lives only
 * for that editor instance.
 */
export function useDemoLocalReleaseGenreCatalog({
  loaded,
  onLoad,
}: DemoLocalReleaseGenreLoad): LocalReleaseGenreCatalogModel {
  const catalog = useGenrePickerDemoProvider({
    value: [],
    onChange: () => undefined,
    loaded,
    onLoad,
  });
  return { catalog, selection };
}
