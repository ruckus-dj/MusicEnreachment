import type { ReleaseRematchModel } from "../../../ui/features/library/ReleaseRematchView";
import {
  musicBrainzKey,
  searchDemoMatchingEditions,
} from "../matching/matchingEditionSearch";
import {
  type CatalogArtist,
  type OriginalRelease,
  originalArtists,
} from "./catalogData";
import { demoMusicBrainzEntityId } from "./musicBrainzLinks";
import { identityId } from "./recordingIdentity";

type Provider = "local" | "musicbrainz";
function isCatalog(name: string): name is "Local" | "MusicBrainz" {
  return name === "Local" || name === "MusicBrainz";
}
export type CatalogOperationReader = (id: string) => {
  state: "queued" | "running" | "failed" | "succeeded";
  stage?: string;
};
type Page = {
  provider: Provider;
  offset: number;
  limit: number;
  total: number;
  items: {
    id: string;
    title: string;
    artist_credit?: string;
    date?: string;
    track_count?: number;
  }[];
};
export type CatalogRequest = { provider: Provider } & (
  | { query: string; offset: number; limit: number }
  | { selected: string; search_operation_id?: string }
);
export type SearchState = {
  catalog: string;
  query: string;
  limit: string;
  version: symbol;
  page?: Page;
  searchId?: string;
  operation?: {
    operation_id: string;
    state: "queued" | "running";
    request: CatalogRequest;
  };
  lookup?: {
    operation_id?: string;
    edition_id: string;
    id: string;
    provider: Provider;
  };
  failed?: boolean;
};

// Only known synthetic hits can resolve to an edition. A page is not a grant.
export function catalogSearch(
  locale: ReleaseRematchModel["locale"],
  version: symbol,
  catalogs: string[],
  editions: { id: string; key: string; release: OriginalRelease }[],
  saved: SearchState | undefined,
  change: (value: SearchState, candidate?: string, refreshId?: string) => void,
  artists: CatalogArtist[] = originalArtists,
  baseURL = "https://musicbrainz.org",
  read?: CatalogOperationReader,
  active: () => boolean = () => true,
  start?: (body: CatalogRequest) => { operation_id: string },
  lookupStage?: (candidate: string) => string | undefined,
): ReleaseRematchModel["search"] {
  const enabled = catalogs.filter(isCatalog);
  if (!enabled.length) return;
  const catalog = saved ? saved.catalog : enabled[0];
  if (!isCatalog(catalog) || !enabled.includes(catalog)) return;
  const provider: Provider = catalog === "Local" ? "local" : "musicbrainz";
  const query = saved?.query ?? "";
  const limit = saved?.limit ?? "2";
  const base = { catalog, query, limit, version };
  const state: SearchState =
    saved?.version === version && saved.catalog === catalog ? saved : base;
  const { operation, page, searchId } = state;
  const scope = editions.filter((item) => item.release.provider === catalog);
  const external = (key: string) =>
    provider === "local"
      ? identityId("local/edition", key)
      : demoMusicBrainzEntityId("release", key);
  const fail = () => change({ ...base, failed: true });
  function finish(
    request: CatalogRequest,
    operation_id?: string,
    stage?: string,
  ) {
    if (
      provider !== request.provider ||
      (provider === "musicbrainz") !== !!operation_id
    )
      return fail();
    if ("selected" in request) {
      const id =
        provider === "local"
          ? request.selected
          : musicBrainzKey(request.selected, baseURL);
      if (
        !id ||
        (request.search_operation_id &&
          (request.search_operation_id !== searchId ||
            !page?.items.some((item) => item.id === id)))
      )
        return fail();
      const matches = scope.filter((item) => external(item.key) === id);
      if (matches.length !== 1) return fail();
      const item = matches[0];
      const terminalStage = read ? stage : lookupStage?.(item.id);
      if (terminalStage === "refresh_required" && operation_id)
        return change({ ...base, page, searchId }, item.id, operation_id);
      const edition = {
        id,
        provider,
        edition_id: identityId(provider + "/edition", item.key),
      };
      change(
        { ...base, page, searchId, lookup: { ...edition, operation_id } },
        item.id,
      );
      return;
    }
    const result = searchDemoMatchingEditions(
      { ...request, catalog },
      scope.map((item) => item.release),
      artists,
      baseURL,
      [],
    );
    if (result.invalidLink) return fail();
    const items: Page["items"] = [];
    for (const hit of result.items) {
      const id = external(hit.id);
      if (!id || items.some((item) => item.id === id)) return fail();
      items.push({
        id,
        title: hit.title,
        artist_credit: hit.artistCredit,
        date: hit.date,
        track_count: hit.trackCount,
      });
    }
    change({
      ...base,
      searchId: operation_id,
      page: {
        provider,
        items,
        total: result.count,
        offset: result.offset,
        limit: request.limit,
      },
    });
  }
  function submit(request: CatalogRequest) {
    if (operation || !active()) return;
    if (provider === "local") return finish(request);
    const { operation_id } = start?.({ ...request }) ?? {
      operation_id: crypto.randomUUID(),
    };
    if (!operation_id || operation_id === searchId) return fail();
    change({
      ...base,
      ...("selected" in request && request.search_operation_id
        ? { page, searchId }
        : {}),
      operation: { operation_id, state: "queued", request },
    });
  }
  function search(offset: number) {
    const value = query.trim();
    if (!value || !Number.isInteger(+limit) || +limit < 1 || +limit > 100)
      return;
    if (provider === "musicbrainz" && musicBrainzKey(value, baseURL)) {
      if (value.length > 2048) return fail();
      return submit({ provider, selected: value });
    }
    if (value.length > 1024) return fail();
    submit({ provider, query: value, limit: +limit, offset });
  }
  return {
    locale,
    catalogs: enabled,
    catalog,
    query,
    limit,
    compact: true,
    offset: page?.offset ?? 0,
    errors: state.failed
      ? [
          {
            id: "failed",
            message:
              locale === "ru"
                ? "Не удалось получить издание. Проверьте запрос и каталог."
                : "Could not load edition. Check the query and catalogue.",
          },
        ]
      : [],
    operation: operation && {
      operation_id: operation.operation_id,
      state: operation.state,
      read(id) {
        if (id !== operation.operation_id || !active()) return;
        const status: ReturnType<CatalogOperationReader> = read?.(id) ?? {
          state: operation.state === "queued" ? "running" : "succeeded",
        };
        if (status.state === "failed") return fail();
        if (status.state === "succeeded")
          return finish(operation.request, id, status.stage);
        change({ ...state, operation: { ...operation, state: status.state } });
      },
    },
    results:
      !operation && page
        ? {
            count: page.total,
            items: page.items.map((hit) => ({
              id: hit.id,
              title: hit.title,
              provider: catalog,
              artistCredit: hit.artist_credit,
              date: hit.date,
              trackCount: hit.track_count,
              formats: [],
              labels: [],
              mediaCount: 0,
              disambiguation: [
                scope.find((item) => external(item.key) === hit.id)?.release
                  .catalog,
                hit.id,
              ]
                .filter(Boolean)
                .join(" · "),
            })),
          }
        : undefined,
    selectedItem: state.lookup && { id: state.lookup.id, provider: catalog },
    onCatalogChange(name) {
      if (isCatalog(name) && enabled.includes(name))
        change({ ...base, catalog: name });
    },
    onLimitChange(value) {
      change({ ...base, limit: value });
    },
    onQueryChange(value) {
      change({ ...base, query: value });
    },
    onSearch: () => search(0),
    onPrevious() {
      if (page?.offset) search(Math.max(0, page.offset - page.limit));
    },
    onNext() {
      if (page && page.offset + page.limit < page.total)
        search(page.offset + page.limit);
    },
    onSelectItem(item) {
      if (
        item.provider !== catalog ||
        !page?.items.some((hit) => hit.id === item.id)
      )
        return;
      if (provider === "musicbrainz" && !searchId) return;
      submit({
        provider,
        selected: item.id,
        ...(searchId ? { search_operation_id: searchId } : {}),
      });
    },
  };
}
