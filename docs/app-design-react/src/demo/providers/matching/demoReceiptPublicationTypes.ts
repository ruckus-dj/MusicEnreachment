import type { AggregateDisposition } from "../../../ui/features/library/AggregatePublicationPreviewView";
import type { PublicationPreviewDetailsState } from "../../../ui/features/library/PublicationPreviewDetailsView";
import type { MatchingReceiptPublicationRequest } from "../../../ui/features/matching/MatchingReceiptPublicationOutlet";
import type { MatchingReceiptPublicationPreview } from "./matchingReceiptPublication";

type ReceiptPublicationPosition = {
  id: string;
  label: string;
  initiallyIncluded: boolean;
  sources: readonly { id: string; label: string }[];
};

export type ReceiptPublicationRow = {
  trackId: string;
  label: string;
  sourceId: string | null;
  disposition: AggregateDisposition;
  diagnostic: string;
  details: PublicationPreviewDetailsState;
};

type ReceiptPublicationFailure = { trackId: string; message: string };

type ReceiptPublicationOutcome = {
  attempted: number;
  published: number;
  failed: readonly ReceiptPublicationFailure[];
  rejected: readonly ReceiptPublicationFailure[];
};

type Selections = MatchingReceiptPublicationRequest["sourceIds"];
type Preview = MatchingReceiptPublicationPreview;

export type ReceiptPublicationData = {
  positions: readonly ReceiptPublicationPosition[];
  pending: ReadonlyMap<
    string,
    { jobId: string; running: boolean; preview: Preview }
  >;
  failures: ReadonlyMap<string, string>;
  outcome: ReceiptPublicationOutcome | null;
  readRows: (preview: Preview) => readonly ReceiptPublicationRow[];
  prepare: (positionId: string, selections: Selections) => Preview;
  submit?: (
    selections: Selections,
    entries: readonly { positionId: string; preview: Preview }[],
  ) => void;
};
