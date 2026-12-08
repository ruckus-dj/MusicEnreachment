import { useCallback, useState } from "react";
import {
  Checkbox,
  GridList,
  GridListItem,
  type Key,
  Link,
  type Selection,
  Text,
} from "react-aria-components";
import {
  ArtistPhotoCaption,
  type LibraryArtistPhoto,
} from "./LibraryArtistPhoto";
import { libraryArtistCardStyles as catalogueStyles } from "./libraryArtistCardStyles";
import { MusicBrainzSourceLink } from "./MusicBrainzSourceLink";

const copyByLocale = {
  en: {
    artistsLibrary: "Library artists",
    performer: "Performer",
    audio: "Audio",
    published: "Published",
    selectArtist: "Select positions by",
    selectArtistHint:
      "Selects every position by this artist, not the artist record.",
    selectPage: "Select on this page",
    positionsOnlyHelp: "Selection applies to positions, not artist records.",
    noArtists: "No artists found.",
    photoThumbnail: "Cropped thumbnail",
  },
  ru: {
    artistsLibrary: "Артисты медиатеки",
    performer: "Исполнитель",
    audio: "Аудио",
    published: "Опубликовано",
    selectArtist: "Выбрать позиции артиста",
    selectArtistHint:
      "Выбирает все позиции этого артиста, а не запись артиста.",
    selectPage: "Выбрать на этой странице",
    positionsOnlyHelp: "Выбор относится к позициям, а не к записям артистов.",
    noArtists: "Артисты не найдены.",
    photoThumbnail: "Кадрированное превью",
  },
} as const;

const selectionGlyph = (
  <svg
    aria-hidden="true"
    viewBox="0 0 16 16"
    fill="none"
    stroke="currentColor"
    strokeWidth="1.8"
    strokeLinecap="round"
    strokeLinejoin="round"
    className="size-3"
  >
    <path d="m3 8 3 3 7-7" />
  </svg>
);

/** Display data for one artist card; counts are resolved by the host. */
export interface LibraryArtistCard {
  id: string;
  name: string;
  href: string;
  monogram?: string;
  palette?: string;
  genres: string[];
  releaseCount: number;
  /** Undefined when the provider does not expose missing-edition data; never inferred as 0. */
  missingEditionCount?: number;
  positionCount: number;
  availableCount: number;
  publishedCount: number;
  /**
   * Optional artist photo supplied by the host. The monogram remains the
   * fallback when this is absent or the image fails to load. The portable
   * view never fetches.
   */
  photo?: LibraryArtistPhoto | null;
  /**
   * Host hint that a provider-linked photo lookup may run for this artist.
   * The view does not render this; the production photo actor reads it.
   */
  photoEligible?: boolean;
  /** Resolved by the selection workspace when an artist is selectable. */
  selection?: ArtistCardSelectionControl;
  /** Provider artist page supplied by the host; absent keeps the link hidden. */
  providerHref?: string | null;
}

/** Per-card or page-wide selection state and action; the card view owns the markup. */
export interface ArtistCardSelectionControl {
  isSelected: boolean;
  isIndeterminate: boolean;
  isDisabled: boolean;
  onChange: (selected: boolean) => void;
}

const artistPalettes = ["clay", "forest", "dusk", "sand", "slate"] as const;

function artistPalette(id: string) {
  let hash = 0;
  for (const character of id)
    hash = (hash * 31 + (character.codePointAt(0) ?? 0)) | 0;
  return artistPalettes[Math.abs(hash) % artistPalettes.length];
}

function ArtistArt({
  artist,
  photo,
  onPhotoError,
}: {
  artist: LibraryArtistCard;
  photo?: LibraryArtistPhoto;
  onPhotoError: () => void;
}) {
  return (
    <span
      className={catalogueStyles.artistArt}
      data-palette={artist.palette ?? artistPalette(artist.id)}
      aria-hidden="true"
    >
      {photo ? (
        <img
          key={photo.src}
          src={photo.src}
          alt=""
          loading="lazy"
          referrerPolicy="no-referrer"
          onError={onPhotoError}
          className={catalogueStyles.artistArtImage}
        />
      ) : (
        (artist.monogram ??
        (artist.name.trim().charAt(0).toLocaleUpperCase() || "?"))
      )}
      <span className={catalogueStyles.artistArtScrim} />
    </span>
  );
}

function photoKey(artist: LibraryArtistCard) {
  return artist.photo ? `${artist.id}\u0000${artist.photo.src}` : undefined;
}

type Copy = (typeof copyByLocale)[keyof typeof copyByLocale];

function ArtistCardContent({
  artist,
  locale,
  copy,
  onPhotoTarget,
}: {
  artist: LibraryArtistCard;
  locale: "en" | "ru";
  copy: Copy;
  onPhotoTarget?: (artistId: string, element: HTMLElement | null) => void;
}) {
  const [failedPhotoKey, setFailedPhotoKey] = useState<string>();
  const key = photoKey(artist);
  const photo =
    artist.photo && key && key !== failedPhotoKey ? artist.photo : undefined;
  const selectionHelpId = `library-artist-position-help-${artist.id}`;
  const setPhotoTarget = useCallback(
    (element: HTMLDivElement | null) => {
      onPhotoTarget?.(artist.id, element);
    },
    [artist.id, onPhotoTarget],
  );

  function markPhotoFailed() {
    if (key) setFailedPhotoKey(key);
  }

  return (
    <>
      {artist.selection && (
        <span
          title={copy.selectArtistHint}
          className="absolute right-3 top-3 z-[2]"
        >
          <Checkbox
            slot="selection"
            aria-label={copy.selectArtist}
            aria-describedby={selectionHelpId}
            isIndeterminate={artist.selection.isIndeterminate}
            className="group/check grid size-9 cursor-pointer place-items-center rounded-lg bg-[var(--surface)] text-[var(--surface)] shadow-[0_1px_2px_rgb(0_0_0/0.16)] data-[focus-visible]:ring-2 data-[focus-visible]:ring-[var(--surface)] data-[focus-visible]:outline-2 data-[focus-visible]:outline-[var(--accent)] data-[focus-visible]:outline-offset-2"
          >
            <span
              aria-hidden="true"
              className="grid size-5 place-items-center rounded border border-[var(--control)] bg-[var(--surface)] text-[var(--surface)] group-data-[indeterminate]/check:border-[var(--accent)] group-data-[indeterminate]/check:bg-[var(--accent)] group-data-[selected]/check:border-[var(--accent)] group-data-[selected]/check:bg-[var(--accent)]"
            >
              {artist.selection.isIndeterminate ? (
                <span className="h-0.5 w-2 rounded bg-current" />
              ) : artist.selection.isSelected ? (
                selectionGlyph
              ) : null}
            </span>
          </Checkbox>
        </span>
      )}
      {artist.selection && (
        <span id={selectionHelpId} className="sr-only">
          {copy.selectArtistHint}
        </span>
      )}
      <div
        ref={setPhotoTarget}
        data-library-artist-id={artist.id}
        className={catalogueStyles.artistMedia}
      >
        <ArtistArt
          artist={artist}
          photo={photo}
          onPhotoError={markPhotoFailed}
        />
      </div>
      <div className={catalogueStyles.artistBody}>
        <span className={catalogueStyles.artistCopy}>
          <Link
            href={artist.href}
            className="block rounded-sm text-sm font-semibold text-[var(--ink)] underline-offset-2 wrap-anywhere hover:underline focus-visible:outline-2 focus-visible:outline-[var(--accent)]"
          >
            {artist.name}
          </Link>
          <Text
            slot="description"
            className="block text-xs text-[var(--muted)] wrap-anywhere"
          >
            {artist.genres.join(" · ") || copy.performer}
          </Text>
          {artist.providerHref && (
            <MusicBrainzSourceLink href={artist.providerHref} locale={locale} />
          )}
        </span>
        <dl className={catalogueStyles.artistStats}>
          <div>
            <dt>{copy.audio}</dt>
            <dd>
              <strong>
                {artist.availableCount} / {artist.positionCount}
              </strong>
            </dd>
          </div>
          <div>
            <dt>{copy.published}</dt>
            <dd>
              <strong>
                {artist.publishedCount} / {artist.positionCount}
              </strong>
            </dd>
          </div>
        </dl>
        {photo ? (
          <ArtistPhotoCaption
            locale={locale}
            photo={photo}
            fallbackCaption={copy.photoThumbnail}
            className={catalogueStyles.artistPhotoCaption}
          />
        ) : null}
      </div>
    </>
  );
}

interface Props {
  locale: "en" | "ru";
  artists: LibraryArtistCard[];
  /** Optional page-wide select; hosts without one render cards only. */
  pageSelectionControl?: ArtistCardSelectionControl;
  /**
   * Host actor hook for lazy photo loading. Called with the mounted card art
   * target so the provider can observe visibility without querying React Aria
   * collection internals.
   */
  onPhotoTarget?: (artistId: string, element: HTMLElement | null) => void;
}

const pageSelectionRow = "flex items-center gap-2 text-sm text-[var(--muted)]";
const pageSelectionHelpId = "library-artist-page-selection-help";

export function LibraryArtistCards({
  locale,
  artists,
  pageSelectionControl,
  onPhotoTarget,
}: Props) {
  const copy = copyByLocale[locale];
  const selectedKeys = new Set<Key>(
    artists
      .filter((artist) => artist.selection?.isSelected)
      .map((artist) => artist.id),
  );
  const disabledKeys = artists
    .filter((artist) => !artist.selection || artist.selection.isDisabled)
    .map((artist) => artist.id);

  function changeSelection(keys: Selection) {
    for (const artist of artists) {
      if (!artist.selection || artist.selection.isDisabled) continue;
      const next =
        keys === "all" ? true : keys instanceof Set && keys.has(artist.id);
      if (next !== artist.selection.isSelected) artist.selection.onChange(next);
    }
  }

  return (
    <>
      {pageSelectionControl ? (
        <div className="mb-3 grid gap-1">
          <div className={pageSelectionRow}>
            <Checkbox
              slot={null}
              aria-label={copy.selectPage}
              aria-describedby={pageSelectionHelpId}
              isSelected={pageSelectionControl.isSelected}
              isIndeterminate={pageSelectionControl.isIndeterminate}
              isDisabled={pageSelectionControl.isDisabled}
              onChange={pageSelectionControl.onChange}
              className="group grid size-8 cursor-pointer place-items-center data-[disabled]:cursor-default data-[disabled]:opacity-45 data-[focus-visible]:outline-2 data-[focus-visible]:outline-[var(--accent)] data-[focus-visible]:outline-offset-2"
            >
              <span
                aria-hidden="true"
                className="grid size-4 place-items-center rounded border border-[var(--control)] bg-[var(--surface)] text-[var(--surface)] group-data-[selected]:border-[var(--accent)] group-data-[selected]:bg-[var(--accent)] group-data-[indeterminate]:border-[var(--accent)] group-data-[indeterminate]:bg-[var(--accent)]"
              >
                {pageSelectionControl.isIndeterminate
                  ? "−"
                  : pageSelectionControl.isSelected
                    ? selectionGlyph
                    : null}
              </span>
            </Checkbox>
            <span>{copy.selectPage}</span>
          </div>
          <p
            id={pageSelectionHelpId}
            className="m-0 text-xs text-[var(--muted)]"
          >
            {copy.positionsOnlyHelp}
          </p>
        </div>
      ) : null}
      <div
        className="contents"
        onKeyDownCapture={(event) => {
          if (
            (event.ctrlKey || event.metaKey) &&
            event.key.toLowerCase() === "a"
          ) {
            event.preventDefault();
            changeSelection("all");
          }
        }}
      >
        <GridList
          aria-label={copy.artistsLibrary}
          layout="grid"
          selectionMode="multiple"
          selectionBehavior="toggle"
          disabledBehavior="selection"
          selectedKeys={selectedKeys}
          disabledKeys={disabledKeys}
          onSelectionChange={changeSelection}
          items={artists}
          className={catalogueStyles.artistGrid}
          renderEmptyState={() => (
            <div className={catalogueStyles.empty}>{copy.noArtists}</div>
          )}
        >
          {(artist) => (
            <GridListItem
              id={artist.id}
              textValue={artist.name}
              className={catalogueStyles.artistCard}
            >
              <ArtistCardContent
                artist={artist}
                locale={locale}
                copy={copy}
                onPhotoTarget={onPhotoTarget}
              />
            </GridListItem>
          )}
        </GridList>
      </div>
    </>
  );
}
