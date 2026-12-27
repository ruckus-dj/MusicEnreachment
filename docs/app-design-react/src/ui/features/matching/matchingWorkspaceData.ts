import type { MatchingReceiptPublicationSource } from "./MatchingReceiptPublicationOutlet";
import type { MatchingSourceInspection } from "./MatchingSourceReview";
import type {
  ManualSearchSelection,
  ManualSearchViewResults,
} from "./manualSearchContract";
import type {
  MatchingWorkspaceLocale,
  MatchingWorkspaceRelease,
} from "./types";

export type MatchingTarget = {
  /** Stable adapter projection key shared by search, routes and drafts, unique across external catalogs. */
  id: string;
  provider: string;
  /** Route slot (local or release), independent of how the edition was loaded. */
  mode: "local" | "provider";
  hasTrackList: boolean;
  detail: readonly (string | undefined)[];
};

export type MatchingDraftEdit = {
  trackId: string;
  sourceId: string;
  action: "add" | "remove";
};

export type MatchingSaveRequest = {
  groupId: string;
  target: MatchingTarget;
  revision: number | string;
  trackIds: readonly string[];
  edits: readonly MatchingDraftEdit[];
  /** Exact links shown in the confirmation; later base changes cannot add links. */
  associations: Readonly<Record<string, readonly string[]>>;
};

export type MatchingGroupData = {
  id: string;
  title: string;
  sourcePath: string;
  sources: readonly MatchingSourceInspection[];
  defaultTarget: MatchingTarget | null;
  compilation?: boolean;
};

export type MatchingBoardData = {
  release: MatchingWorkspaceRelease;
  associations: Readonly<Record<string, readonly string[]>>;
  review?: {
    threshold: number;
    pairs: readonly { sourceId: string; trackId: string; score: number }[];
    reason?: "changed" | "unconfirmed";
  };
  positionLabels: Readonly<Record<string, string>>;
};

export type MatchingReceiptData = {
  id: string;
  groupTitle: string;
  releaseTitle: string;
  links: {
    key: string;
    source: string;
    positionId: string;
    position: string;
  }[];
  remaining: { key: string; name: string }[];
  publication?: MatchingReceiptPublicationSource;
};

export type MatchingSearchRequest = {
  catalog?: string;
  query: string;
  limit: number;
  offset: number;
};

export type MatchingSearchResult = ManualSearchViewResults & {
  offset: number;
  unavailable?: readonly string[];
  invalidLink?: boolean;
};

export type MatchingPreparationRequest = {
  value: string;
  /** Exact identity supplied by an earlier release lookup, if any. */
  selectedId?: string;
};

export type MatchingWorkspaceData = {
  locale: MatchingWorkspaceLocale;
  group: MatchingGroupData | null;
  navigation?: {
    previous?: string;
    next?: string;
    index: number;
    total: number;
  };
  targets: readonly MatchingTarget[];
  revision: MatchingSaveRequest["revision"];
  catalogs: readonly string[];
  initialSearchLimit: number;
  search: (request: MatchingSearchRequest) => Promise<MatchingSearchResult>;
  preparationEnabled: boolean;
  prepare: (
    request: MatchingPreparationRequest,
  ) => Promise<ManualSearchSelection | undefined>;
  describePositions: (
    target: MatchingTarget | null | undefined,
    localReleaseId?: string,
  ) => { hint: string; orderLabel?: string };
  readBoard: (target: MatchingTarget) => MatchingBoardData | null;
  /** Omit the target for the latest receipt; pass null for no matching target. */
  readReceipt: (
    target?: MatchingTarget | null,
  ) => MatchingReceiptData | undefined;
  saveLinks: (
    request: MatchingSaveRequest,
  ) => { receiptId: string } | undefined;
};

export type MatchingWorkspaceRequest = { groupId?: string };
export type ReadMatchingWorkspace = (
  request: MatchingWorkspaceRequest,
) => MatchingWorkspaceData;

export type MatchingSelection = (
  selection: ManualSearchSelection & Pick<MatchingTarget, "mode">,
) => void;
