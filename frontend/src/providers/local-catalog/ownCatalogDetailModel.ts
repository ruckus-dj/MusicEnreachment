import type { LocalProviderItem } from "../../api/generated/client.schemas";
import type { OwnCatalogDetail } from "../../ui/features/local-catalog/OwnCatalogAdapter";
import type { OwnCatalogRecordFact } from "../../ui/features/local-catalog/OwnCatalogDetailsView";
import { formatLocalDuration } from "../../ui/features/local-release/localReleaseFormModel";
import {
  type OwnCatalogType,
  ownCatalogArtistCredit,
  ownCatalogGenreNames,
  ownCatalogReleaseTitle,
} from "./ownCatalogModel";

/** Projects the authoritative record; the portable route handles loading and actions. */
export function ownCatalogDetail(
  type: OwnCatalogType,
  item: LocalProviderItem,
): OwnCatalogDetail {
  const fact = (
    kind: OwnCatalogRecordFact["kind"],
    value?: string | null,
  ): OwnCatalogRecordFact => ({ kind, value });
  const title =
    type === "artists"
      ? item.name
      : type === "recordings"
        ? item.title
        : ownCatalogReleaseTitle(item);
  const edition = item.edition;
  const facts = [fact("providerKey", item.provider_key)];
  if (type === "artists")
    facts.push(fact("name", item.name), fact("sortName", item.sort_name));
  if (type === "recordings")
    facts.push(
      fact("recordingArtists", ownCatalogArtistCredit(item)),
      fact("duration", formatLocalDuration(item.duration_ms)),
    );
  if (type === "releases")
    facts.push(
      fact("releaseGroup", item.release_group_title),
      fact("releaseTitle", item.title),
      fact("releaseArtists", ownCatalogArtistCredit(item)),
      fact("primaryType", item.release_group_primary_type),
      fact(
        "secondaryTypes",
        (item.release_group_secondary_types ?? []).join(", "),
      ),
      fact("language", item.language),
      fact("script", item.script),
      fact("releaseDate", edition?.release_date),
      fact("country", edition?.country),
      fact("format", edition?.format),
      fact("label", edition?.label),
      fact("catalogNumber", edition?.catalog_number),
      fact("disambiguation", edition?.disambiguation),
    );
  facts.push(fact("genres", ownCatalogGenreNames(item).join(", ")));
  if (type !== "releases")
    facts.push(fact("tags", (item.tags ?? []).join(", ")));
  return {
    title: title ?? "",
    facts,
    tracks:
      type === "releases"
        ? (item.tracks ?? []).map((track, index) => ({
            id: track.id || String(index),
            number: String(track.displayed_number || index + 1),
            title: track.title_override || track.recording_title || undefined,
            provider: track.provider_code,
            durationMs:
              track.duration_override_ms ?? track.recording_duration_ms,
          }))
        : undefined,
  };
}
