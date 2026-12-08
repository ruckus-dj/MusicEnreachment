import { useEffect } from "react";
import type { LibraryPageModel } from "../../app/MeloTroveProvider";
import type { Locale } from "../../i18n/types";
import { incomingGroupsListHref } from "../incoming/incomingGroupsRoute";
import { sourcesHref } from "../sources/sourcesRoute";
import {
  type LibraryCatalogPageState,
  LibraryCatalogPageView,
  type LibraryCatalogSummary,
} from "./LibraryCatalogPageView";
import type { LibraryCatalogResults } from "./LibraryCatalogResults";
import { LibrarySelectionScreenFrame } from "./LibrarySelectionScreenFrame";
import {
  LibrarySelectionControlContext,
  useLibrarySelectionScreen,
} from "./LibrarySelectionWorkspace";
import {
  libraryCatalogLoadError,
  libraryCatalogMembershipError,
} from "./libraryCatalogMessages";
import {
  type LibraryListQuery,
  libraryListRouteHref,
} from "./libraryListRoute";
import { LIBRARY_PAGE_SIZE } from "./libraryRouteState";
import { useLibraryRouteState } from "./useLibraryRouteState";

type CatalogReadStatus =
  | { kind: "loading" }
  | { kind: "failure"; detail?: string; status?: number; retry: () => void }
  | {
      kind: "ready";
      hasItems: boolean;
      total: number;
    };

export type LibraryCatalogRead = {
  summary: LibraryCatalogSummary | null;
  results: LibraryCatalogResults;
  status: CatalogReadStatus;
};

/** Providers read the requested page. The UI controls how the request changes. */
export type LibraryCatalogReader = (
  query: LibraryListQuery,
) => LibraryPageModel<LibraryCatalogRead>;

export function LibraryCatalogRoute({
  locale,
  hash,
  useModel,
}: {
  locale: Locale;
  hash?: string;
  useModel: LibraryCatalogReader;
}) {
  const controls = useLibraryRouteState(hash);
  const { route, page, adoptedRoute, setPage, reset } = controls;
  const { page: read, selection: membership } = useModel(route);
  const selection = useLibrarySelectionScreen(
    membership,
    locale,
    hash ?? libraryListRouteHref(route),
    true,
  );
  const totalItems = read.status.kind === "ready" ? read.status.total : 0;
  const totalPages = Math.max(1, Math.ceil(totalItems / LIBRARY_PAGE_SIZE));

  // Loading, errors and a not-yet-adopted Back/Forward URL cannot clamp a page.
  useEffect(() => {
    if (adoptedRoute && read.status.kind === "ready" && page > totalPages)
      setPage(totalPages, totalPages);
  }, [adoptedRoute, page, read.status.kind, setPage, totalPages]);

  const summary = read.summary;
  const pristine =
    route.query === "" &&
    route.publication === "all" &&
    route.availability === "all";
  const emptyLibrary =
    summary !== null &&
    summary.artists === 0 &&
    summary.releases === 0 &&
    summary.positions === 0;
  const status = read.status;
  const state: LibraryCatalogPageState =
    status.kind === "loading"
      ? { status: "loading" }
      : status.kind === "failure"
        ? {
            status: "error",
            message:
              status.detail || libraryCatalogLoadError(locale, status.status),
            onRetry: status.retry,
          }
        : status.hasItems
          ? {
              status: "results",
              membershipError:
                membership?.kind === "failure"
                  ? {
                      message: libraryCatalogMembershipError(
                        locale,
                        membership.reason,
                      ),
                      onRetry: membership.retry,
                    }
                  : undefined,
            }
          : {
              status: "empty",
              reason:
                emptyLibrary && pristine
                  ? "library"
                  : route.publication === "published" &&
                      summary?.published === 0
                    ? "unpublished"
                    : pristine
                      ? "view"
                      : "filtered",
              onReset: pristine ? undefined : reset,
              addSourceHref: emptyLibrary && pristine ? sourcesHref : undefined,
            };
  const screen = (
    <LibraryCatalogPageView
      locale={locale}
      summary={summary}
      incomingHref={incomingGroupsListHref()}
      view={route.view}
      onViewChange={controls.setView}
      search={controls.searchInput}
      onSearch={controls.setSearch}
      filter={controls.filter}
      onFilter={controls.setFilter}
      publication={route.publication}
      availability={route.availability}
      onPublicationChange={controls.setPublication}
      onAvailabilityChange={controls.setAvailability}
      onResetFilters={reset}
      state={state}
      results={read.results}
      page={Math.min(page, totalPages)}
      totalPages={totalPages}
      totalItems={totalItems}
      hasPrevious={route.offset !== 0}
      hasNext={route.offset + LIBRARY_PAGE_SIZE < totalItems}
      onPageChange={(next) => setPage(next, totalPages)}
    />
  );
  return selection ? (
    <LibrarySelectionControlContext.Provider value={selection.control}>
      <LibrarySelectionScreenFrame {...selection.frame}>
        {screen}
      </LibrarySelectionScreenFrame>
    </LibrarySelectionControlContext.Provider>
  ) : (
    screen
  );
}
