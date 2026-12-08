import type { OperationsListSortColumn } from "./OperationsList";

export const operationsStatusFilters = [
  "attention",
  "all",
  "failed",
  "running",
  "queued",
] as const;

export const operationsKindFilters = [
  "publication",
  "analysis",
  "removal",
  "matching",
] as const;

const sortColumns: readonly OperationsListSortColumn[] = [
  "target",
  "operation",
  "state",
  "created",
];

export type OperationsStatusFilter = (typeof operationsStatusFilters)[number];
export type OperationsKindSelection =
  | (typeof operationsKindFilters)[number]
  | "all";
export type OperationsSortColumn = OperationsListSortColumn;
export type OperationsSortDirection = "asc" | "desc";

/** Portable operations list state: filters, sort and page offset. */
export interface OperationsListQuery {
  status: OperationsStatusFilter;
  kind: OperationsKindSelection;
  sort: OperationsSortColumn;
  direction: OperationsSortDirection;
  offset: number;
}

export const defaultOperationsListQuery: OperationsListQuery = {
  status: "attention",
  kind: "all",
  sort: "created",
  direction: "desc",
  offset: 0,
};

export const operationsPageSize = 50;
export const operationsSearchLimit = 200;

export function operationsLastPageOffset(total: number) {
  return Math.max(
    0,
    Math.floor((total - 1) / operationsPageSize) * operationsPageSize,
  );
}

export function isOperationsStatusFilter(
  value: string,
): value is OperationsStatusFilter {
  return operationsStatusFilters.some((candidate) => candidate === value);
}

export function isOperationsKindSelection(
  value: string,
): value is OperationsKindSelection {
  return (
    value === "all" ||
    operationsKindFilters.some((candidate) => candidate === value)
  );
}

export function isOperationsSortColumn(
  value: string,
): value is OperationsSortColumn {
  return sortColumns.some((candidate) => candidate === value);
}
