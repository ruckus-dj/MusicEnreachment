import type { Locale } from "../../i18n/types";
import type { SourceError } from "./sourceError";

/** Optional host-specific copy, displayed only after an accepted write. */
export type SourceWriteNotice = Readonly<Record<Locale, string>>;

export type SourceRootChange =
  | { field: "name"; value: string }
  | { field: "path"; value: string }
  | { field: "mode"; value: "in_place" | "staged" };

export type SourceRootUpdateResult =
  | { ok: true }
  | { ok: false; error: "pathOverlap" | SourceError };

export type SourceRootUpdate = (
  change: SourceRootChange,
) => Promise<SourceRootUpdateResult>;

export type SourceRemovalSnapshot = Readonly<{
  id: string;
  path: string;
  locationCount: number;
  /** Opaque evidence for hosts that can distinguish same-count inventories. */
  inventoryRevision?: string;
}>;

export type SourceRootRemoveResult =
  | { ok: true; notice?: SourceWriteNotice }
  | { ok: false; reason: "activeWork" | "changed" }
  | { ok: false; reason: "rejected"; error: SourceError };

export type SourceRootRemovalModel = {
  snapshot: SourceRemovalSnapshot;
  activeWork?: boolean;
  busy?: boolean;
  /** Revalidate the confirmation against current source data before removing. */
  remove: (snapshot: SourceRemovalSnapshot) => Promise<SourceRootRemoveResult>;
};
