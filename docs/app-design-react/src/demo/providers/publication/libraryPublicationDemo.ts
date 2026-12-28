import {
  type CatalogArtist,
  effectivePublicationTags,
  effectiveReleaseTitle,
  effectiveReleaseYear,
  metadataChanged,
  type OriginalRelease,
  type OriginalTrack,
  originalArtistName,
  publicationMetadataIssues,
  type SourceFiles,
} from "../library/catalogData";
import { demoReleasePrimaryArtistId } from "../library/libraryPrimaryArtistDemo";
import {
  canProjectTransition,
  type SourceReference,
} from "../library/sourceMaps";
import {
  choosePublicationOutput,
  demoIsLosslessCodec,
  demoOutputCodec,
  type PublicationDestination,
} from "./publicationOutput";

export type DemoPublicationMode = "ordinary" | "forced";
type Disposition =
  | "create"
  | "update"
  | "unchanged"
  | "skipped"
  | "unprocessable"
  | "blocked";

export interface DemoPublicationCatalog {
  publicationSource?: (
    release: OriginalRelease,
    track: OriginalTrack,
  ) => SourceReference | undefined;
  publicationHeld?: (releaseId: string, positionId: string) => boolean;
  releases: readonly OriginalRelease[];
  files: SourceFiles;
  artists: CatalogArtist[];
  destination: PublicationDestination;
  /** The standalone demo only implements the fixture's destination projection. */
  hasCustomTemplate?: boolean;
  firstPublicationBlocker?: (
    position: DemoPublicationPosition,
  ) => "release_primary_artist_required" | undefined;
  inventoryVersion: number;
}

export interface DemoPublicationPosition {
  release_id: string;
  position_id: string;
}

export interface DemoPublicationRow extends DemoPublicationPosition {
  mode: DemoPublicationMode;
  disposition: Disposition;
  reason?: string;
  resolved_path?: string;
  path_clash: boolean;
  downgrade: boolean;
  source?: SourceFiles[string];
  renderedPath?: string;
  current: OriginalTrack["published"];
  output?: NonNullable<OriginalTrack["published"]>;
  evidence?: string;
}

/** Compare exact metadata values, without depending on object key order. */
function canonical(value: unknown): string {
  if (Array.isArray(value)) return `[${value.map(canonical).join(",")}]`;
  if (value && typeof value === "object")
    return `{${Object.entries(value)
      .sort(([a], [b]) => (a < b ? -1 : a === b ? 0 : 1))
      .map(([key, item]) => `${JSON.stringify(key)}:${canonical(item)}`)
      .join(",")}}`;
  return JSON.stringify(value) ?? "null";
}

export type PublicationAuthority = Pick<
  DemoPublicationCatalog,
  "publicationSource" | "publicationHeld"
>;

// undefined is a legacy fixture without source tracking. null means that
// publication cannot prove which pair the output would actually represent.
export function publicationReference(
  catalog: PublicationAuthority,
  release: OriginalRelease,
  track: OriginalTrack,
) {
  const current = track.published?.sourceReference;
  const next = catalog.publicationSource?.(release, track);
  if (!next)
    return catalog.publicationSource || current || release.acceptedAlbumMap
      ? null
      : undefined;
  if (
    next.pair !== next.map.positions[track.id] ||
    next.epoch !== (next.map.epoch ?? 1) ||
    next.generation !== (current?.generation ?? 0) + 1 ||
    !canProjectTransition(release, track, current?.map, next.map)
  )
    return null;
  return next;
}

function planPosition(
  catalog: DemoPublicationCatalog,
  position: DemoPublicationPosition,
  mode: DemoPublicationMode,
): DemoPublicationRow {
  const row: DemoPublicationRow = {
    ...position,
    mode,
    disposition: "skipped",
    path_clash: false,
    downgrade: false,
    current: null,
  };
  const release = catalog.releases.find(({ id }) => id === position.release_id);
  const track = release?.tracks.find(({ id }) => id === position.position_id);
  if (!release || !track) return { ...row, reason: "position_not_found" };

  const current = track.published;
  const reference = publicationReference(catalog, release, track);
  if (catalog.publicationHeld?.(release.id, track.id))
    return {
      ...row,
      current,
      disposition: "blocked",
      reason: "publication_attempt_active",
    };
  if (reference === null)
    return { ...row, current, disposition: "blocked", reason: "withheld" };
  const file = track.sourceId ? catalog.files[track.sourceId] : undefined;
  const source = file?.available && file.locations?.length ? file : undefined;
  const issues = publicationMetadataIssues(release, track);
  if (issues.length)
    return {
      ...row,
      current,
      source,
      disposition: "unprocessable",
      reason: "invalid_metadata",
    };
  if (!source)
    return {
      ...row,
      current,
      disposition: current ? "blocked" : "skipped",
      reason: track.sourceId ? "missing_audio" : "source_selection_required",
    };
  const firstBlocker = !current
    ? catalog.firstPublicationBlocker?.(position)
    : undefined;
  if (catalog.hasCustomTemplate || firstBlocker)
    return {
      ...row,
      current,
      source,
      disposition: "blocked",
      reason: firstBlocker ?? "publication_path_unavailable",
    };

  const projection =
    reference && reference.epoch > 1
      ? { ...track, editionDate: reference.map.year ?? "" }
      : track;
  const target = choosePublicationOutput(source, {
    ...catalog.destination,
    artist: originalArtistName(
      demoReleasePrimaryArtistId(release, catalog.artists) ?? release.artistId,
      catalog.artists,
    ),
    year: effectiveReleaseYear(release, projection),
    release: effectiveReleaseTitle(release),
    position: track.position,
    title: track.title,
  });
  if (!target.container || (current && current.container !== target.container))
    return {
      ...row,
      current,
      source,
      disposition: "blocked",
      reason: "publication_format_unavailable",
    };
  const path = current?.path ?? target.path;
  if (publicationPathOwned(catalog, position, path))
    return {
      ...row,
      current,
      source,
      disposition: "blocked",
      reason: "resolved_path_unavailable",
    };
  const output = {
    ...current,
    sourceReference: reference,
    path,
    container: target.container,
    codec: demoOutputCodec(source.codec, catalog.destination.format),
    sourceId: source.id,
    tags: effectivePublicationTags(
      release,
      projection,
      catalog.artists,
      catalog.files,
      target.container,
    ),
    coverHash: track.coverHash ?? null,
    lyrics: track.lyrics ?? null,
    readAt: current?.readAt ?? "",
  };
  const unchanged =
    mode === "ordinary" &&
    current?.sourceId === source.id &&
    current.codec === output.codec &&
    !metadataChanged(release, projection, catalog.artists) &&
    canonical(current.tags) === canonical(output.tags) &&
    (current.coverHash ?? null) === output.coverHash &&
    (current.lyrics ?? null) === output.lyrics &&
    current.path === target.path;
  const currentSource = current?.sourceId
    ? catalog.files[current.sourceId]
    : undefined;
  const currentBitrate =
    currentSource?.codec === current?.codec
      ? currentSource?.bitrate
      : undefined;
  const downgrade =
    (demoIsLosslessCodec(current?.codec) &&
      !demoIsLosslessCodec(source.codec)) ||
    (current?.codec === "MP3" &&
      source.codec === "MP3" &&
      Boolean(
        currentBitrate && source.bitrate && source.bitrate < currentBitrate,
      ));
  return {
    ...row,
    current,
    source,
    output,
    disposition: unchanged ? "unchanged" : current ? "update" : "create",
    resolved_path: output.path,
    renderedPath: target.path,
    downgrade,
    evidence: canonical({
      mode,
      inventoryVersion: catalog.inventoryVersion,
      destination: catalog.destination,
      source,
      output,
      current,
      target,
      downgrade,
    }),
  };
}

export function planDemoPublication(
  catalog: DemoPublicationCatalog,
  positions: readonly DemoPublicationPosition[],
  mode: DemoPublicationMode = "ordinary",
): DemoPublicationRow[] {
  const rows = positions.map((position) =>
    planPosition(catalog, position, mode),
  );
  const paths = new Map<string, number>();
  for (const row of rows) {
    if (isReadyPublication(row) && row.resolved_path)
      paths.set(row.resolved_path, (paths.get(row.resolved_path) ?? 0) + 1);
  }
  return rows.map((row) => ({
    ...row,
    path_clash: Boolean(
      isReadyPublication(row) &&
        row.resolved_path &&
        (paths.get(row.resolved_path) ?? 0) > 1,
    ),
  }));
}

export function isReadyPublication(row: DemoPublicationRow) {
  return row.disposition === "create" || row.disposition === "update";
}

export function publicationPathOwned(
  catalog: Pick<DemoPublicationCatalog, "releases">,
  position: DemoPublicationPosition,
  path: string,
) {
  return catalog.releases.some((release) =>
    release.tracks.some(
      (track) =>
        (release.id !== position.release_id ||
          track.id !== position.position_id) &&
        track.published?.path === path,
    ),
  );
}

/** Validate and settle this position only; sibling successes are not freshness inputs. */
export function settleDemoPublication(
  catalog: DemoPublicationCatalog,
  prepared: DemoPublicationRow,
): OriginalTrack["published"] {
  if (!isReadyPublication(prepared) || !prepared.evidence) return null;
  const live = planPosition(
    catalog,
    { release_id: prepared.release_id, position_id: prepared.position_id },
    prepared.mode,
  );
  if (
    !isReadyPublication(live) ||
    live.evidence !== prepared.evidence ||
    !live.output
  )
    return null;
  return { ...live.output, readAt: new Date().toISOString() };
}
