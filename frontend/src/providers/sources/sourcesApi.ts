import type { SourceRootResponse } from "../../api/generated/client.schemas";
import type { SourceError } from "../../ui/features/sources/sourceError";
import {
  type SourceMessageKey,
  sourceMessage,
} from "../../ui/features/sources/sourceMessages";
import type { SourceInventoryFacts } from "../../ui/features/sources/sourceRootFacts";
import type { Locale } from "../../ui/i18n/locale";

export {
  renderSourceError,
  type SourceError,
} from "../../ui/features/sources/sourceError";

class SourceRequestError extends Error {
  constructor(readonly sourceError: SourceError) {
    super("Source request failed");
  }
}

export function sourceError(
  key: SourceMessageKey,
  values?: Record<string, string | number>,
): SourceError {
  return { type: "message", key, values };
}

export function sourceMessageFailure(
  key: SourceMessageKey,
  values?: Record<string, string | number>,
  suffix?: SourceError,
): Error {
  return new SourceRequestError({ ...sourceError(key, values), suffix });
}

export function sourceDiagnosticFailure(
  diagnostic: string,
  suffix?: SourceError,
): Error {
  return new SourceRequestError({
    type: "diagnostic",
    message: diagnostic,
    suffix,
  });
}

type SourceAction = "list" | "read" | "create" | "edit" | "delete";
export const sourceSettingsMutationKey = ["source-settings"] as const;

export function message(reason: unknown): SourceError {
  if (reason instanceof SourceRequestError) return reason.sourceError;
  if (reason instanceof Error)
    return { type: "diagnostic", message: reason.message };
  return sourceError("requestFailed");
}

export function sourceResponseError(
  response: { status: number; data?: { detail?: string } },
  fallback: SourceError,
): Error {
  return new SourceRequestError(
    response.data?.detail
      ? { type: "diagnostic", message: response.data.detail }
      : fallback,
  );
}

export function sourceFailure(
  action: SourceAction,
  response: { status: number; data?: { detail?: string } },
  _locale?: Locale,
): Error {
  if (response.status === 404)
    return new SourceRequestError(sourceError("sourceMissing"));
  if (response.status === 409)
    return new SourceRequestError(sourceError("sourceConflict"));
  if (response.status === 400 && action === "delete")
    return new SourceRequestError(sourceError("deleteConfirmationStale"));
  if (response.status === 400 && (action === "create" || action === "edit"))
    return new SourceRequestError(sourceError("sourcePathRejected"));
  return sourceResponseError(
    response,
    sourceError("serverError", { status: response.status }),
  );
}

export function statusLabel(
  status: SourceRootResponse["status"],
  locale: Locale,
): string {
  if (status === "available") return sourceMessage(locale, "sourceAvailable");
  if (status === "unavailable")
    return sourceMessage(locale, "sourceUnavailable");
  return sourceMessage(locale, "sourceUnchecked");
}

export function sourceInventoryFacts(
  root: SourceRootResponse,
): SourceInventoryFacts {
  return {
    count: root.scan_generation > 0 ? root.location_count : undefined,
    path: root.inventory_path,
    stale: root.stale,
  };
}

export function inventoryAvailabilityNote(
  root: SourceRootResponse,
  locale: Locale,
): string {
  return root.status === "unavailable" && root.scan_generation > 0
    ? sourceMessage(locale, "scannedInventoryUnavailable")
    : "";
}

export function inventoryScopeNote(
  root: SourceRootResponse,
  locale: Locale,
): string {
  return root.stale && root.inventory_path
    ? sourceMessage(locale, "oldInventoryPath", { path: root.inventory_path })
    : "";
}
