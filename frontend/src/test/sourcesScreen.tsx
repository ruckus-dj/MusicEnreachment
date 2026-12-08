import { useProductionSourcesReaders } from "../providers/sources/SourcesScreen";
import { useHashLocation } from "../ui/app/hashLocation";
import { SourcesContent } from "../ui/features/sources/SourcesRouteOutlet";
import { parseSourcesRoute } from "../ui/features/sources/sourcesRoute";

/** Standalone embedding for tests; the app root supplies its own parsed route. */
export function SourcesScreen() {
  const hash = useHashLocation();
  const route = parseSourcesRoute(hash) ?? { view: "list" };
  return (
    <SourcesContent route={route} useReaders={useProductionSourcesReaders} />
  );
}
