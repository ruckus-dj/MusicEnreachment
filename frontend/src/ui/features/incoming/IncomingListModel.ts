import type { Locale } from "../../i18n/types";
import type { IncomingPublicationModel } from "./incomingPublicationModel";
import type { IncomingTagComparisonSource } from "./incomingTagComparisonModel";

export type IncomingGroupName = {
  album?: string;
  path?: string;
  otherFiles?: number;
};

export type IncomingListFile = {
  id: string;
  name: string;
  path?: string;
  title?: string;
  artist?: string;
  album?: string;
  discNumber?: number;
  trackNumber?: number;
  trackTag?: string;
  canMove: boolean;
  canCreateGroup: boolean;
};

export type IncomingListGroup = {
  id: string;
  name: IncomingGroupName | string;
  artist?: string;
  grouping?: "manual" | "automatic";
  evaluation?:
    | {
        code: "incomplete" | "confident" | "compilation";
        params?: Record<string, string | number>;
      }
    | string;
  files: readonly IncomingListFile[];
  members: number;
  paths: number;
  ready: number;
  pathEvidence?: readonly { key: string; path: string; root?: string }[];
  folderPaths: readonly string[];
};

/** Identities from the accepted regrouping state, not from an optimistic edit. */
export type IncomingRegrouped = {
  sourceGroupId?: string;
  /** Omit when a later snapshot superseded this edit and focus should not move. */
  destinationGroupId?: string;
  /** Hosts whose groups can be re-keyed can reconcile existing disclosures. */
  remappedGroupIds?: ReadonlyMap<string, string | undefined>;
};

/** Expected failures are reported in the host snapshot; return no result. */
export type IncomingRegroupResult =
  | IncomingRegrouped
  | undefined
  | Promise<IncomingRegrouped | undefined>;

/** Snapshot facts and data actions. Route, disclosures and focus belong to UI. */
export type IncomingListModel = {
  locale: Locale;
  hidden?: boolean;
  refresh: () => void;
  loading?: boolean;
  error?: string;
  notice?: string;
  showProcessingStages?: boolean;
  matchingCount: number;
  publication?: Omit<IncomingPublicationModel, "initialStatus">;
  groups?: {
    rows: readonly IncomingListGroup[];
    regrouping?: "moving" | "moved" | "split" | "stale" | "failed";
    comparison?: (
      groupId: string,
      names: ReadonlyMap<string, string>,
    ) => IncomingTagComparisonSource;
    move: (
      groupId: string,
      fileId: string,
      targetGroupId: string,
    ) => IncomingRegroupResult;
    split: (groupId: string, fileId: string) => IncomingRegroupResult;
  };
};
