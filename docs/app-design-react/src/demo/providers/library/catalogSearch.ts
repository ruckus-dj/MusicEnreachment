import { createUUID } from "../../../ui/createUUID";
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
  offset: number;
  limit: number;
  total: number;
  items: {
    provider: Provider;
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
  retry?: CatalogRequest;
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
  const catalog =
    saved && isCatalog(saved.catalog) && enabled.includes(saved.catalog)
      ? saved.catalog
      : "";
  const query = saved?.query ?? "";
  const limit = saved?.limit ?? "10";
  const base = { catalog, query, limit, version };
  const state: SearchState =
    saved?.version === version && saved.catalog === catalog ? saved : base;
  const { operation, page, searchId } = state;
  const names = { local: "Local", musicbrainz: "MusicBrainz" } as const;
  const available = (provider: Provider) =>
    enabled.includes(names[provider]) &&
    (!catalog || names[provider] === catalog);
  const scope = (provider: Provider) =>
    editions.filter((item) => item.release.provider === names[provider]);
  const external = (provider: Provider, key: string) =>
    provider === "local"
      ? identityId("local/edition", key)
      : demoMusicBrainzEntityId("release", key);
  const fail = () =>
    change({
      ...base,
      page,
      searchId,
      failed: true,
      retry: operation?.request,
    });

  function windowFor(provider: Provider, offset: number, size: number) {
    const releases = scope(provider).map((item) => item.release);
    // Synthetic cards are in memory. A combined offset may start midway
    // through a provider's own page.
    const result = searchDemoMatchingEditions(
      {
        query: query.trim(),
        catalog: names[provider],
        limit: releases.length || 1,
        offset: 0,
      },
      releases,
      artists,
      baseURL,
      [],
    );
    const items: Page["items"] = [];
    for (const hit of result.items.slice(offset, offset + size)) {
      const id = external(provider, hit.id);
      if (!id || items.some((item) => item.id === id)) return;
      items.push({
        provider,
        id,
        title: hit.title,
        artist_credit: hit.artistCredit,
        date: hit.date,
        track_count: hit.trackCount,
      });
    }
    return { total: result.count, offset, limit: size, items };
  }
  function finish(
    request: CatalogRequest,
    operation_id?: string,
    stage?: string,
  ) {
    const { provider } = request;
    if (!available(provider) || (provider === "musicbrainz") !== !!operation_id)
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
            !page?.items.some(
              (item) => item.provider === provider && item.id === id,
            )))
      )
        return fail();
      const matches = scope(provider).filter(
        (item) => external(provider, item.key) === id,
      );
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
    if (!page) return fail();
    const remote = windowFor(provider, request.offset, request.limit);
    if (!remote) return fail();
    change({
      ...base,
      searchId: operation_id,
      page: {
        ...page,
        total: page.total + remote.total,
        items: [...page.items, ...remote.items].slice(0, page.limit),
      },
    });
  }
  function submit(request: CatalogRequest, prefix?: Page) {
    if (!active() || !available(request.provider)) return;
    if (request.provider === "local") return finish(request);
    if (operation) return;
    const { operation_id } = start?.({ ...request }) ?? {
      operation_id: createUUID(),
    };
    if (!operation_id || operation_id === searchId) return fail();
    change({
      ...base,
      page: prefix,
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
    if (!enabled.length) return;
    if (musicBrainzKey(value, baseURL)) {
      if (!available("musicbrainz") || value.length > 2048) return fail();
      return submit({ provider: "musicbrainz", selected: value });
    }
    if (value.length > 1024 || /:\/\/|^\/\/|^https?:/i.test(value))
      return fail();
    const prefix = available("local")
      ? windowFor("local", offset, +limit)
      : { offset, limit: +limit, items: [], total: 0 };
    if (!prefix) return fail();
    if (!available("musicbrainz")) return change({ ...base, page: prefix });
    submit(
      {
        provider: "musicbrainz",
        query: value,
        limit: Math.max(1, +limit - prefix.items.length),
        offset: Math.max(0, offset - prefix.total),
      },
      prefix,
    );
  }
  return {
    locale,
    catalogs: enabled,
    catalog,
    query,
    limit,
    compact: true,
    pending: !!operation,
    offset: page?.offset ?? 0,
    errors: state.failed
      ? [
          {
            id: "failed",
            onRetry: () =>
              state.retry
                ? submit(state.retry, page)
                : search(page?.offset ?? 0),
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
    results: page
      ? {
          count: page.total,
          items: page.items.map((hit) => ({
            id: hit.id,
            title: hit.title,
            provider: names[hit.provider],
            artistCredit: hit.artist_credit,
            date: hit.date,
            trackCount: hit.track_count,
            formats: [],
            labels: [],
            mediaCount: 0,
            disambiguation: [
              scope(hit.provider).find(
                (item) => external(hit.provider, item.key) === hit.id,
              )?.release.catalog,
              hit.id,
            ]
              .filter(Boolean)
              .join(" · "),
          })),
        }
      : undefined,
    selectedItem: state.lookup && {
      id: state.lookup.id,
      provider: names[state.lookup.provider],
    },
    onCatalogChange(name) {
      if (!name || (isCatalog(name) && enabled.includes(name)))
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
      const provider = page?.items.find(
        (hit) => names[hit.provider] === item.provider && hit.id === item.id,
      )?.provider;
      if (!provider) return;
      if (provider === "musicbrainz" && !searchId) return;
      submit({
        provider,
        selected: item.id,
        ...(provider === "musicbrainz" && searchId
          ? { search_operation_id: searchId }
          : {}),
      });
    },
  };
}
