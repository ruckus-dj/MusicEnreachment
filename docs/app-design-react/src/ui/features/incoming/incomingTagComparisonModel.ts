import type { IncomingTagEncodingReviewSource } from "./IncomingTagEncodingReviewOutlet";

export type IncomingComparisonField =
  | "disc"
  | "track"
  | "title"
  | "artist"
  | "albumArtist"
  | "album"
  | "date"
  | "catalog"
  | "country"
  | "releaseMBID"
  | "isrc";

export type IncomingComparisonFile = {
  id: string;
  name: string;
  tags?: Record<string, string[] | null>;
  displayTags?: Record<string, string[] | null>;
  fields: readonly {
    key: IncomingComparisonField;
    values: readonly string[];
    different: boolean;
    corrected: boolean;
  }[];
  fallbackArtist?: readonly string[];
  correction?: { automatic: number; candidates: number };
};

export type IncomingTagComparison = {
  files: readonly IncomingComparisonFile[];
  neighbors: readonly {
    key: string;
    name: string;
    folder: string;
    reason: "manual" | "unavailable" | "conflict" | "fields";
    currentUsesArtist: boolean;
    neighborUsesArtist: boolean;
    differences: readonly {
      key: IncomingComparisonField;
      current: readonly string[];
      neighbor: readonly string[];
    }[];
  }[];
};

export type IncomingTagComparisonSource = {
  read: () => IncomingTagComparison;
  encoding?: IncomingTagEncodingReviewSource;
};
