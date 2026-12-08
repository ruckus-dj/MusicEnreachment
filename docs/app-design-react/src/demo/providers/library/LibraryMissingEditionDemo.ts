import type { LibraryMissingEditionSource } from "../../../ui/features/library/useLibraryMissingEdition";

/** Counts, position details, and completeness are unknown in these fixtures. */
type MissingEditionFixture = {
  id: string;
  year: string;
  country: string;
  format: string;
  disambiguation: string;
  titles: string[];
};

export function demoMissingEditionSource(
  key: string,
  editions: readonly MissingEditionFixture[],
): LibraryMissingEditionSource {
  return {
    key,
    useEditionPage: ({ offset, limit }) => ({
      status: editions.length ? "ready" : "empty",
      total: editions.length,
      editions: editions.slice(offset, offset + limit).map((edition) => ({
        key: edition.id,
        label: [
          edition.year,
          edition.country,
          edition.format,
          edition.disambiguation,
        ]
          .filter(Boolean)
          .join(" · "),
        trackCount: null,
      })),
    }),
    useEditionTracks: ({ editionKey }) => {
      const selected = editions.find((edition) => edition.id === editionKey);
      return {
        status: "ready",
        tracks: selected
          ? {
              complete: null,
              trackCount: null,
              tracks: selected.titles.map((title, index) => ({
                key: `${selected.id}:${index}`,
                title,
              })),
            }
          : null,
      };
    },
  };
}
