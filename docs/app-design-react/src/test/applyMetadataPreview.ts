import {
  type CatalogArtist,
  effectivePublicationTags,
  effectiveReleaseTitle,
  effectiveReleaseYear,
  metadataChanged,
  type OriginalRelease,
  originalArtistName,
  originalArtists,
  originalFiles,
  publicationMetadataIssues,
  type SourceFiles,
} from "../demo/providers/library/catalogData";
import {
  choosePublicationOutput,
  demoOutputCodec,
  fixturePublicationDestination,
  type PublicationDestination,
} from "../demo/providers/publication/publicationOutput";

/** Builds publication baselines for the metadata projection tests. */
export function applyMetadataPreview(
  releases: OriginalRelease[],
  selected: Set<string>,
  files: SourceFiles = originalFiles,
  artists: CatalogArtist[] = originalArtists,
  destination: PublicationDestination = fixturePublicationDestination,
): OriginalRelease[] {
  const next = structuredClone(releases);
  for (const release of next)
    for (const track of release.tracks) {
      if (!selected.has(track.id)) continue;
      if (publicationMetadataIssues(release, track).length) continue;
      const file = track.sourceId ? files[track.sourceId] : undefined;
      if (!track.published && !(file?.available && file.locations?.length))
        continue;
      if (track.published && !metadataChanged(release, track, artists))
        continue;
      const output =
        !track.published && file
          ? choosePublicationOutput(file, {
              ...destination,
              artist: originalArtistName(release.artistId, artists),
              year: effectiveReleaseYear(release),
              release: effectiveReleaseTitle(release),
              position: track.position,
              title: track.title,
            })
          : undefined;
      const tags = effectivePublicationTags(
        release,
        track,
        artists,
        files,
        output?.container,
      );
      const coverHash = track.coverHash || null;
      const lyrics = track.lyrics || null;
      if (track.published)
        track.published = { ...track.published, tags, coverHash, lyrics };
      else if (file && output)
        track.published = {
          tags,
          coverHash,
          lyrics,
          codec: demoOutputCodec(file.codec, destination.format),
          container: output.container,
          sourceId: track.sourceId,
          path: output.path,
          readAt: "Только в памяти макета",
        };
      else continue;
      track.metadataBaseline = structuredClone(tags);
      track.metadataBaselineExtras = { coverHash, lyrics };
    }
  return next;
}
