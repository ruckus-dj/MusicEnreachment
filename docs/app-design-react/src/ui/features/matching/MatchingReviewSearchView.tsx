import type { ReactNode } from "react";
import { localReleaseMessages } from "../local-release/localReleaseMessages";
import {
  ManualReleasePreparationOutlet,
  type ManualReleasePreparationSource,
} from "./ManualReleasePreparationOutlet";
import {
  ManualSearchOutlet,
  type ManualSearchSource,
} from "./ManualSearchOutlet";

type MatchingReviewSearchViewProps = {
  locale: "en" | "ru";
  search: ManualSearchSource;
  preparation: ManualReleasePreparationSource;
  /** Effective (corrected where available) tags of the currently selected file. */
  sourceTags?: Record<string, readonly string[] | null>;
  compilation?: boolean;
  createLocalReleaseHref?: string;
  children?: ReactNode;
};

/**
 * Shared shell for the manual release search and preparation pair. Queries,
 * drafts, pending operations and selection authority stay with the bound
 * controllers; this module owns the layout and the selected-file suggestion.
 */
export function MatchingReviewSearchView({
  locale,
  search,
  preparation,
  sourceTags,
  compilation = false,
  createLocalReleaseHref,
  children,
}: MatchingReviewSearchViewProps) {
  return (
    <div
      data-matching-candidates
      className="h-full min-h-0 min-w-0 overflow-y-auto p-1"
    >
      <ManualSearchOutlet
        source={search}
        locale={locale}
        compact
        suggestedQuery={queryFromTags(sourceTags, compilation)}
        actions={
          <>
            <ManualReleasePreparationOutlet
              source={preparation}
              locale={locale}
              compact
            />
            {createLocalReleaseHref ? (
              <a
                className="inline-flex min-h-9 w-fit max-w-full items-center rounded-sm text-sm font-medium underline decoration-[var(--control)] underline-offset-4 hover:decoration-current focus-visible:outline-2 focus-visible:outline-[var(--accent)] pointer-coarse:min-h-11"
                href={createLocalReleaseHref}
              >
                {localReleaseMessages[locale].title}
              </a>
            ) : null}
          </>
        }
      />
      {children}
    </div>
  );
}

export function queryFromTags(
  tags: MatchingReviewSearchViewProps["sourceTags"],
  compilation: boolean,
) {
  const fields = new Map<string, string>();
  for (const [key, values] of Object.entries(tags ?? {})) {
    const field = key
      .trim()
      .toUpperCase()
      .replace(/[\s_-]+/g, "");
    if (
      !["ALBUMARTIST", "ARTIST", "ALBUM"].includes(field) ||
      fields.has(field)
    )
      continue;
    const value = values?.map((text) => text.trim()).find(Boolean);
    if (value) fields.set(field, value);
  }
  if (compilation) return fields.get("ALBUM") ?? "";
  const artist = fields.get("ALBUMARTIST") ?? fields.get("ARTIST");
  return [artist, fields.get("ALBUM")].filter(Boolean).join(" ");
}
