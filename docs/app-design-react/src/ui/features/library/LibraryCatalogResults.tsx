import { type ComponentProps, useContext } from "react";
import {
  LibraryAlbumListView,
  type LibraryAlbumListViewProps,
} from "./LibraryAlbumListView";
import { LibraryArtistCards } from "./LibraryArtistCards";
import { LibrarySelectionControlContext } from "./LibrarySelectionWorkspace";
import { LibraryTrackListView } from "./LibraryTrackListView";
import type {
  LibraryModelReader,
  LibraryModelSource,
} from "./libraryModelSource";
import { useLibraryArtistPhotoVisibility } from "./useLibraryArtistPhotoVisibility";

/** Typed artist leaf model; the page supplies the locale. */
export type LibraryCatalogArtistModel = Omit<
  ComponentProps<typeof LibraryArtistCards>,
  "locale"
>;

/** Artist results pass host facts plus the reader that resolves visible photos. */
export type LibraryCatalogArtistResults = LibraryModelSource<
  LibraryCatalogArtistModel,
  [visibleIDs?: ReadonlySet<string>]
> & {
  /**
   * IDs whose provider links permit a lazy photo lookup. The portable
   * visibility hook observes only these; the host reader still filters them.
   */
  photoEligibleIDs?: readonly string[];
};

/** Typed track leaf model; the page supplies the locale. */
export type LibraryCatalogTrackResults = Omit<
  ComponentProps<typeof LibraryTrackListView>,
  "locale"
>;

/** Typed album leaf model; the page supplies the locale. */
export type LibraryCatalogAlbumModel = Omit<
  LibraryAlbumListViewProps,
  "locale" | "expandedId" | "onToggleExpanded"
>;

/** Read expanded-edition data only at the mounted album-results leaf. */
export type LibraryCatalogAlbumResults = {
  model: LibraryModelSource<
    LibraryCatalogAlbumModel,
    [expandedId: string | null]
  >;
};

type AlbumExpansion = Pick<
  LibraryAlbumListViewProps,
  "expandedId" | "onToggleExpanded"
>;

function ArtistCards({
  locale,
  model,
}: {
  locale: "en" | "ru";
  model: LibraryCatalogArtistModel;
}) {
  const control = useContext(LibrarySelectionControlContext);
  if (!control) return <LibraryArtistCards locale={locale} {...model} />;
  return (
    <LibraryArtistCards
      locale={locale}
      {...model}
      artists={model.artists.map((artist) => ({
        ...artist,
        selection: control({ kind: "artist", id: artist.id }),
      }))}
      pageSelectionControl={control({ kind: "page" })}
    />
  );
}

function AlbumList({
  locale,
  model,
  expansion,
}: {
  locale: "en" | "ru";
  model: LibraryCatalogAlbumModel;
  expansion: AlbumExpansion;
}) {
  const control = useContext(LibrarySelectionControlContext);
  if (!control)
    return <LibraryAlbumListView locale={locale} {...model} {...expansion} />;
  const album = model.albums.find((row) => row.id === expansion.expandedId);
  const releaseId = album?.selectionReleaseId;
  const detail = model.detail;
  return (
    <LibraryAlbumListView
      locale={locale}
      {...model}
      {...expansion}
      albums={model.albums.map((row) => ({
        ...row,
        selection: row.selectionReleaseId
          ? control({ kind: "release", id: row.selectionReleaseId })
          : null,
      }))}
      pageSelection={control({ kind: "page" })}
      detail={
        detail?.kind === "positions" && releaseId
          ? {
              ...detail,
              releaseSelection: detail.releaseSelectionScope
                ? control(detail.releaseSelectionScope)
                : undefined,
              positions: detail.positions.map((row) => ({
                ...row,
                selection: control({
                  kind: "position",
                  position: {
                    release_id: releaseId,
                    position_id: row.id,
                    title: row.title,
                    release_title: album.title ?? "",
                  },
                }),
              })),
            }
          : detail
      }
    />
  );
}

/** Results selected by their typed leaf, not by a host-rendered tree. */
export type LibraryCatalogResults =
  | ({ kind: "artists" } & LibraryCatalogArtistResults)
  | ({ kind: "tracks" } & LibraryCatalogTrackResults)
  | ({ kind: "albums" } & LibraryCatalogAlbumResults);

function ReadArtistCards({
  locale,
  useModel,
  photoEligibleIDs,
}: { locale: "en" | "ru" } & Pick<
  LibraryModelReader<LibraryCatalogArtistModel, [ReadonlySet<string>?]>,
  "useModel"
> & { photoEligibleIDs?: readonly string[] }) {
  const { visibleIDs, onPhotoTarget } = useLibraryArtistPhotoVisibility(
    photoEligibleIDs ?? [],
  );
  const model = useModel(visibleIDs);
  return model ? (
    <ArtistCards
      locale={locale}
      model={{
        ...model,
        onPhotoTarget: photoEligibleIDs ? onPhotoTarget : undefined,
      }}
    />
  ) : null;
}

function ReadAlbumList({
  locale,
  useModel,
  expansion,
}: {
  locale: "en" | "ru";
  expansion: AlbumExpansion;
} & Pick<
  LibraryModelReader<LibraryCatalogAlbumModel, [string | null]>,
  "useModel"
>) {
  const model = useModel(expansion.expandedId);
  return model ? (
    <AlbumList locale={locale} model={model} expansion={expansion} />
  ) : null;
}

/**
 * Selects and mounts the typed result leaf. Optional readers run only while
 * their result leaf is mounted.
 */
export function LibraryCatalogResultView({
  locale,
  results,
  albumExpansion,
}: {
  locale: "en" | "ru";
  results: LibraryCatalogResults;
  albumExpansion: AlbumExpansion;
}) {
  const control = useContext(LibrarySelectionControlContext);
  switch (results.kind) {
    case "artists": {
      return "useModel" in results ? (
        <ReadArtistCards
          locale={locale}
          key={results.key}
          useModel={results.useModel}
          photoEligibleIDs={results.photoEligibleIDs}
        />
      ) : (
        <ArtistCards locale={locale} model={results} />
      );
    }
    case "tracks":
      return (
        <LibraryTrackListView
          locale={locale}
          rows={
            control
              ? results.rows.map((row) => ({
                  ...row,
                  selection: row.selectionReleaseId
                    ? control({
                        kind: "position",
                        position: {
                          release_id: row.selectionReleaseId,
                          position_id: row.id,
                          title: row.title,
                          release_title: row.releaseTitle ?? "",
                        },
                      })
                    : undefined,
                }))
              : results.rows
          }
          pageSelection={
            control ? control({ kind: "page" }) : results.pageSelection
          }
          label={results.label}
        />
      );
    case "albums": {
      const { model } = results;
      return "useModel" in model ? (
        <ReadAlbumList
          locale={locale}
          key={model.key}
          useModel={model.useModel}
          expansion={albumExpansion}
        />
      ) : (
        <AlbumList locale={locale} model={model} expansion={albumExpansion} />
      );
    }
  }
}
