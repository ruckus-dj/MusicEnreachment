import type { LibraryPositionPage } from "../../api/generated/client.schemas";
import type { LibraryCatalogTrackResults } from "../../ui/features/library/LibraryCatalogResults";
import type { LibraryTrackRow } from "../../ui/features/library/LibraryTrackListView";
import {
  libraryPositionHref,
  libraryReleaseHref,
} from "../../ui/features/library/libraryDetailRoute";
import { libraryArtistRouteHref } from "./libraryRoute";
import { musicBrainzProviderHref } from "./musicBrainzLinks";

type Position = LibraryPositionPage["items"][number];

const untitledTitle = { en: "Untitled", ru: "Без названия" } as const;

function positionCredits(position: Position): LibraryTrackRow["credits"] {
  return position.artists.map((credit) => ({
    name: credit.credit_name || credit.artist_name || "",
    href: credit.artist_id ? libraryArtistRouteHref(credit.artist_id) : null,
    joinPhrase: credit.join_phrase,
  }));
}

type LibraryPositionRowsProps = {
  items: LibraryPositionPage["items"];
};

/**
 * Pure track-row projection for the portable track leaf. The live screen and
 * tests can build the typed result without mounting the route.
 */
export function libraryPositionRowsModel({
  items,
  locale,
  musicBrainzBaseURL = "",
}: LibraryPositionRowsProps & {
  locale: "en" | "ru";
  musicBrainzBaseURL?: string;
}): LibraryCatalogTrackResults {
  const rows: LibraryTrackRow[] = items.map((position) => {
    const title = position.title || untitledTitle[locale];
    return {
      id: position.id,
      title,
      durationMs: position.provider_duration_ms,
      href: libraryPositionHref(position.release.id, position.id),
      releaseTitle: position.release.title,
      releaseHref: libraryReleaseHref(position.release.id),
      credits: positionCredits(position),
      positionNumber: {
        kind: "index",
        position: position.position,
        displayedNumber: position.displayed_number,
      },
      medium: { number: position.medium },
      hasAudio: position.audio_available,
      variantCount: position.source_variant_count,
      providerHref: musicBrainzProviderHref(
        musicBrainzBaseURL,
        "recording",
        position.recording_provider_links,
      ),
      published: Boolean(position.publication),
      selectionReleaseId: position.release.id,
    };
  });
  return {
    rows,
  };
}
