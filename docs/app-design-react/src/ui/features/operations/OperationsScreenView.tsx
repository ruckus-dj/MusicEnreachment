import { useEffect, useLayoutEffect, useRef, useState } from "react";
import type { SortDescriptor } from "react-aria-components";
import { navigateHash, useHashLocation } from "../../app/hashLocation";
import type { Locale } from "../../i18n/types";
import { MatchingRecheckAbandonDialog } from "./MatchingRecheckAbandonDialog";
import {
  OperationsList,
  type OperationsListFilterOption,
} from "./OperationsList";
import {
  isOperationsKindSelection,
  isOperationsSortColumn,
  isOperationsStatusFilter,
  operationsKindFilters,
  operationsLastPageOffset,
  operationsPageSize,
  operationsSearchLimit,
  operationsStatusFilters,
} from "./operationsFilters";
import {
  defaultOperationsLocation,
  type OperationsLocation,
  operationsLocationHref,
  parseOperationsLocation,
} from "./operationsLocation";
import {
  presentOperationRow,
  presentOperationsFailure,
  presentOperationsNotice,
} from "./operationsRowPresentation";
import {
  type OperationsScreenCopy,
  operationsScreenCopy,
} from "./operationsScreenCopy";
import type {
  OperationsAbandonPreview,
  OperationsActionFailure,
  OperationsFailure,
  OperationsNotice,
  OperationsPendingAction,
  OperationsReadStatus,
  OperationsRowAction,
  OperationsScreenRow,
} from "./operationsScreenModel";
import type { OperationsPipelineSnapshot } from "./pipelineSnapshot";
import { useOperationsHeadingFocus } from "./useOperationsHeadingFocus";

/**
 * Portable operations screen composition.
 *
 * The list, details dialog and row actions already come from the shared
 * `OperationsList`. This module adds the remaining screen-level presentation
 * both hosts render identically: status/kind filter options, sortable headers,
 * the optional live pipeline summary, the pagination range label and the
 * matching recheck abandonment modal.
 *
 * The UI owns search and hash navigation. Hosts read the requested page and
 * own data access, actions and settlement. Neither adapter passes JSX or DOM
 * objects across this boundary.
 */

export interface OperationsReadRequest {
  location: OperationsLocation;
  /** Trimmed and length-limited; case is preserved for the host. */
  search: string;
}

interface OperationsReadPage {
  /** Effective offset of the returned rows. The demo can clamp before slicing. */
  offset: number;
  total: number;
  /** The total is authoritative enough to replace an out-of-range hash. */
  canClamp: boolean;
}

export interface OperationsScreenModel {
  locale: Locale;
  issueCount?: number;
  rows: OperationsScreenRow[];
  read?: OperationsReadStatus;
  /** Feedback for the latest completed action. */
  notice?: OperationsNotice;
  /** Feedback for a failed action. */
  actionError?: OperationsActionFailure;
  pendingAction?: OperationsPendingAction;
  /** Live background capacity and scan-run snapshot. */
  pipeline?: OperationsPipelineSnapshot;
  onRefresh?: () => void;
  isRefreshing?: boolean;
  page: OperationsReadPage;
}

export type OperationsModelSource = (
  request: OperationsReadRequest,
) => OperationsScreenModel;

function paginationLabel(
  copy: OperationsScreenCopy,
  locale: Locale,
  { offset, total }: OperationsReadPage,
) {
  const format = new Intl.NumberFormat(locale);
  return copy.paginationRange
    .replace("{from}", format.format(Math.min(offset + 1, total)))
    .replace(
      "{to}",
      format.format(Math.min(offset + operationsPageSize, total)),
    )
    .replace("{total}", format.format(total));
}

export function OperationsScreenView({
  useModel,
}: {
  useModel: OperationsModelSource;
}) {
  const hash = useHashLocation();
  const location = parseOperationsLocation(hash);
  const [query, setQuery] = useState("");
  const search = query.trim().slice(0, operationsSearchLimit);
  const [abandonPreview, setAbandonPreview] =
    useState<OperationsAbandonPreview>();
  const [abandonError, setAbandonError] = useState<OperationsFailure>();
  const [abandonBusy, setAbandonBusy] = useState(false);
  const [previewFailure, setPreviewFailure] =
    useState<OperationsActionFailure>();
  const abandonInFlight = useRef(false);
  const currentPage = useRef<object | undefined>(undefined);
  useLayoutEffect(() => {
    currentPage.current = { hash, search };
    setAbandonPreview(undefined);
    setPreviewFailure(undefined);
    return () => {
      currentPage.current = undefined;
    };
  }, [hash, search]);
  const {
    locale,
    issueCount,
    rows,
    read,
    notice,
    actionError,
    pendingAction,
    pipeline,
    onRefresh,
    isRefreshing,
    page,
  } = useModel({ location, search });
  const displayedActionError = previewFailure ?? actionError;
  const { headingRef, focusHeading } = useOperationsHeadingFocus();
  const focusAfterAbandon = useRef(false);
  useLayoutEffect(() => {
    if (!abandonPreview && focusAfterAbandon.current) {
      focusAfterAbandon.current = false;
      focusHeading();
    }
  }, [abandonPreview, focusHeading]);
  const copy = operationsScreenCopy[locale];
  const lastOffset = operationsLastPageOffset(page.total);
  const correctedHref =
    page.canClamp && location.offset > lastOffset
      ? operationsLocationHref({ ...location, offset: lastOffset })
      : undefined;
  useEffect(() => {
    if (correctedHref && correctedHref !== hash)
      navigateHash(correctedHref, true);
  }, [correctedHref, hash]);

  function updateLocation(next: Partial<OperationsLocation>) {
    navigateHash(operationsLocationHref({ ...location, ...next }));
  }

  async function requestAbandon(
    rowId: string,
    action: Extract<OperationsRowAction, { kind: "abandon" }>,
  ) {
    if (abandonInFlight.current || abandonPreview) return;
    abandonInFlight.current = true;
    const origin = currentPage.current;
    const isCurrent = () =>
      origin === currentPage.current && window.location.hash === hash;
    setPreviewFailure(undefined);
    try {
      const preview = await action.readPreview();
      if (isCurrent() && preview) {
        setAbandonError(undefined);
        setAbandonPreview(preview);
      }
    } catch {
      if (isCurrent()) setPreviewFailure({ rowId, action: "abandon" });
    } finally {
      abandonInFlight.current = false;
    }
  }

  async function confirmAbandon() {
    if (!abandonPreview || abandonInFlight.current) return;
    abandonInFlight.current = true;
    const origin = currentPage.current;
    const isCurrent = () =>
      origin === currentPage.current && window.location.hash === hash;
    setAbandonBusy(true);
    setAbandonError(undefined);
    try {
      const result = await abandonPreview.confirm();
      if (!isCurrent()) return;
      if (result.kind === "error") setAbandonError(result.failure);
      else {
        focusAfterAbandon.current = result.kind === "removed";
        setAbandonPreview(undefined);
      }
    } catch {
      if (isCurrent()) setAbandonError({});
    } finally {
      abandonInFlight.current = false;
      if (currentPage.current) setAbandonBusy(false);
    }
  }

  const listRows = rows.map((row) =>
    presentOperationRow(
      row,
      locale,
      pendingAction,
      (rowId, action) => void requestAbandon(rowId, action),
    ),
  );
  const statusOptions: OperationsListFilterOption[] =
    operationsStatusFilters.map((value) => ({
      value,
      label:
        value === "attention"
          ? copy.attention
          : value === "all"
            ? copy.allStatuses
            : copy[value],
    }));
  const kindOptions: OperationsListFilterOption[] = [
    { value: "all", label: copy.allKinds },
    ...operationsKindFilters.map((value) => ({
      value,
      label:
        value === "publication"
          ? copy.kindPublication
          : value === "analysis"
            ? copy.kindAnalysis
            : value === "removal"
              ? copy.kindRemoval
              : copy.kindMatching,
    })),
  ];
  const sortDescriptor: SortDescriptor = {
    column: location.sort,
    direction: location.direction === "asc" ? "ascending" : "descending",
  };

  return (
    <>
      <OperationsList
        copy={
          issueCount === undefined
            ? copy
            : {
                ...copy,
                description: `${copy.description} ${copy.issueCount.replace("{count}", new Intl.NumberFormat(locale).format(issueCount))}`,
              }
        }
        locale={locale}
        rows={listRows}
        rowActionsPageKey={JSON.stringify([hash, search])}
        status={read?.kind}
        error={
          read?.kind === "error"
            ? presentOperationsFailure(read, "load", locale)
            : undefined
        }
        notice={notice ? presentOperationsNotice(notice, locale) : undefined}
        actionError={
          displayedActionError
            ? {
                rowId: displayedActionError.rowId,
                message: presentOperationsFailure(
                  displayedActionError,
                  displayedActionError.action,
                  locale,
                ),
              }
            : undefined
        }
        pipeline={pipeline}
        headingRef={headingRef}
        onRefresh={onRefresh}
        isRefreshing={isRefreshing}
        sortDescriptor={sortDescriptor}
        onSortChange={({ column, direction }) => {
          if (typeof column !== "string" || !isOperationsSortColumn(column))
            return;
          updateLocation({
            sort: column,
            direction: direction === "ascending" ? "asc" : "desc",
            offset: 0,
          });
        }}
        filters={{
          query,
          onQueryChange: (value) => {
            setQuery(value);
            if (location.offset !== 0) updateLocation({ offset: 0 });
          },
          status: location.status,
          statusOptions,
          onStatusChange: (value) => {
            if (isOperationsStatusFilter(value))
              updateLocation({ status: value, offset: 0 });
          },
          kind: location.kind,
          kindOptions,
          onKindChange: (value) => {
            if (isOperationsKindSelection(value))
              updateLocation({ kind: value, offset: 0 });
          },
          onResetFilters: () => {
            setQuery("");
            updateLocation({
              status: defaultOperationsLocation.status,
              kind: defaultOperationsLocation.kind,
              offset: 0,
            });
          },
        }}
        pagination={
          rows.length > 0 && page.total > 0
            ? {
                label: paginationLabel(copy, locale, page),
                onPrevious:
                  page.offset > 0
                    ? () =>
                        updateLocation({
                          offset: Math.max(0, page.offset - operationsPageSize),
                        })
                    : undefined,
                onNext:
                  page.offset + operationsPageSize < page.total
                    ? () =>
                        updateLocation({
                          offset: page.offset + operationsPageSize,
                        })
                    : undefined,
              }
            : undefined
        }
      />
      {abandonPreview && (
        <MatchingRecheckAbandonDialog
          locale={locale}
          positions={abandonPreview.positions}
          busy={abandonBusy}
          error={
            abandonError
              ? presentOperationsFailure(abandonError, "abandon", locale)
              : undefined
          }
          onConfirm={confirmAbandon}
          onCancel={() => {
            if (!abandonInFlight.current) setAbandonPreview(undefined);
          }}
        />
      )}
    </>
  );
}
