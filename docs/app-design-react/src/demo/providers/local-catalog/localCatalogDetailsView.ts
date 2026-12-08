import type { LocalCatalogType } from "../../../ui/features/local-catalog/localCatalogRoute";
import type { OwnCatalogDetail } from "../../../ui/features/local-catalog/OwnCatalogAdapter";
import type { OwnCatalogRecordFact } from "../../../ui/features/local-catalog/OwnCatalogDetailsView";
import { formatLocalDuration } from "../../../ui/features/local-release/localReleaseFormModel";
import {
  localCatalogArtistNames,
  localCatalogGenreNames,
  localCatalogRecordingTitle,
  localCatalogReleaseTitle,
} from "./localCatalogModel";
import type {
  LocalProviderRecord,
  LocalProviderState,
} from "./localProviderModel";

type LocalCatalogDetailsInput = {
  state: LocalProviderState;
  type: LocalCatalogType;
  record: LocalProviderRecord;
};

/**
 * JSX-free projection of one Local catalog record into the shared details view.
 * The provider resolves the record, not navigation or screen state.
 */
export function localCatalogDetail({
  state,
  type,
  record,
}: LocalCatalogDetailsInput): OwnCatalogDetail {
  const fact = (
    kind: OwnCatalogRecordFact["kind"],
    value?: string | null,
  ): OwnCatalogRecordFact => ({
    kind,
    value,
  });
  const title =
    type === "artists"
      ? record.name
      : type === "recordings"
        ? localCatalogRecordingTitle(record)
        : localCatalogReleaseTitle(record);
  const artists = localCatalogArtistNames(state, record.artistIds).join(", ");
  const facts = [fact("providerKey", record.key)];
  if (type === "artists") {
    const related = state.items.releases
      .filter((release) => release.artistIds?.includes(record.id))
      .map(localCatalogReleaseTitle)
      .join(", ");
    facts.push(
      fact("name", record.name),
      fact("sortName", record.sortName),
      fact("relatedReleases", related),
    );
  }
  if (type === "recordings") {
    const usedIn = state.items.releases
      .filter((release) =>
        release.tracks?.some((track) => track.recordingId === record.id),
      )
      .map(localCatalogReleaseTitle)
      .join(", ");
    facts.push(
      fact("recordingArtists", artists),
      fact("duration", formatLocalDuration(record.duration_ms)),
      fact("explicit", record.explicit),
      fact("isrc", record.isrcs),
      fact("recordingUsedIn", usedIn),
    );
  }
  if (type === "releases")
    facts.push(
      fact("releaseGroup", record.release_group_title),
      fact("releaseArtists", artists),
      fact("primaryType", record.primaryType),
      fact("language", record.language),
      fact("script", record.script),
      fact("releaseDate", record.release_date),
      fact("country", record.country_code),
      fact("format", record.format),
      fact("label", record.label),
      fact("catalogNumber", record.catalog_number),
    );
  facts.push(
    fact("disambiguation", record.disambiguation),
    fact("genres", localCatalogGenreNames(record).join(", ")),
    fact("tags", record.tags),
  );
  return {
    title: title ?? "",
    facts,
    tracks:
      type === "releases"
        ? (record.tracks ?? []).map((track, index) => {
            const recording = state.items.recordings.find(
              (item) => item.id === track.recordingId,
            );
            const duration =
              track.durationOverrideMs === "" ||
              track.durationOverrideMs == null
                ? recording?.duration_ms
                : track.durationOverrideMs;
            return {
              id: track.id || String(index),
              number: String(index + 1),
              title:
                track.titleOverride ||
                (recording ? localCatalogRecordingTitle(recording) : undefined),
              provider: recording?.provider,
              durationMs: duration,
            };
          })
        : undefined,
  };
}
