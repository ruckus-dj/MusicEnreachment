import { type ReactNode, useId } from "react";
import { localReleaseMessages } from "../local-release/localReleaseMessages";
import {
  ManualReleasePreparationOutlet,
  type ManualReleasePreparationSource,
} from "./ManualReleasePreparationOutlet";
import {
  ManualSearchOutlet,
  type ManualSearchSource,
} from "./ManualSearchOutlet";
import { matchingCandidatesPanel } from "./MatchingWorkspaceLayout";

type MatchingReviewSearchViewProps = {
  locale: "en" | "ru";
  search: ManualSearchSource;
  preparation: ManualReleasePreparationSource;
  /** Effective (corrected where available) tags of the currently selected file. */
  sourceTags?: Record<string, readonly string[] | null>;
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
  createLocalReleaseHref,
  children,
}: MatchingReviewSearchViewProps) {
  const headingId = useId();
  return (
    <section
      data-matching-candidates
      className={matchingCandidatesPanel}
      aria-labelledby={headingId}
    >
      <h2
        id={headingId}
        data-matching-search-heading
        className="m-0 mb-3 text-base font-semibold"
      >
        {locale === "ru" ? "Найти издание" : "Find a release"}
      </h2>
      <ManualSearchOutlet
        source={search}
        locale={locale}
        compact
        suggestedQuery={queryFromTags(sourceTags)}
      />
      <div className="mt-2 grid min-w-0 items-start gap-x-4 border-t border-[var(--line)] pt-1 sm:grid-cols-[minmax(0,1fr)_auto]">
        <ManualReleasePreparationOutlet
          source={preparation}
          locale={locale}
          compact
        />
        {createLocalReleaseHref ? (
          <a
            className="inline-flex min-h-9 w-fit max-w-full items-center rounded-sm text-sm font-medium text-[var(--ink)] underline decoration-[var(--control)] underline-offset-4 hover:decoration-current focus-visible:outline-2 focus-visible:outline-[var(--accent)] pointer-coarse:min-h-11"
            href={createLocalReleaseHref}
          >
            {localReleaseMessages[locale].title}
          </a>
        ) : null}
      </div>
      {children}
    </section>
  );
}

function queryFromTags(tags: MatchingReviewSearchViewProps["sourceTags"]) {
  const fields = new Map<string, string>();
  for (const [key, values] of Object.entries(tags ?? {})) {
    const field = key
      .trim()
      .toUpperCase()
      .replace(/[\s_]+/g, "");
    if (
      !["ALBUMARTIST", "ARTIST", "ALBUM"].includes(field) ||
      fields.has(field)
    )
      continue;
    const value = values?.map((text) => text.trim()).find(Boolean);
    if (value) fields.set(field, value);
  }
  const artist = fields.get("ALBUMARTIST") ?? fields.get("ARTIST");
  return [artist, fields.get("ALBUM")].filter(Boolean).join(" ");
}
