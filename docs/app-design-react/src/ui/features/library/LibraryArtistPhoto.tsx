import type { Locale } from "../../i18n/types";

const copyByLocale = {
  en: {
    photo: "Photo",
    source: "Wikimedia Commons",
  },
  ru: {
    photo: "Фото",
    source: "Wikimedia Commons",
  },
} as const;

/** Attribution-bearing photo supplied by the host for one artist. */
export interface LibraryArtistPhoto {
  /** Wikimedia thumbnail URL. */
  src: string;
  /** Optional localized caption for the credited image. */
  caption?: string;
  /** Wikimedia Commons file page; omitted only when the host lacks it. */
  sourceUrl?: string | null;
  /** Author credit supplied by the source. */
  author?: string | null;
  /** Human-readable license name. */
  license?: string | null;
  /** License deed/machine-readable URL when the source provides one. */
  licenseUrl?: string | null;
}

const creditClass =
  "m-0 text-[11px] leading-snug text-[var(--muted)] wrap-anywhere [&_a]:font-medium [&_a]:text-[var(--accent-strong)] [&_a]:underline-offset-2 [&_a:hover]:underline";

/**
 * Shared attribution line for an artist photo. The host owns the photo and its
 * credit; this view only formats the fields it was given.
 */
export function ArtistPhotoCredit({
  locale,
  photo,
  fallbackCaption,
  className = creditClass,
}: {
  locale: Locale;
  photo: LibraryArtistPhoto;
  /** Localized label used only when the photo itself has no caption. */
  fallbackCaption?: string;
  className?: string;
}) {
  const copy = copyByLocale[locale];
  return (
    <p className={className}>
      {photo.caption ?? fallbackCaption ?? copy.photo}
      {photo.author ? (
        <>
          {" · "}
          {copy.photo}: {photo.author}
        </>
      ) : null}
      {photo.license ? (
        <>
          {" · "}
          {photo.licenseUrl ? (
            <a href={photo.licenseUrl} target="_blank" rel="noreferrer">
              {photo.license}
            </a>
          ) : (
            photo.license
          )}
        </>
      ) : null}
      {photo.sourceUrl ? (
        <>
          {" · "}
          <a href={photo.sourceUrl} target="_blank" rel="noreferrer">
            {copy.source}
          </a>
        </>
      ) : null}
    </p>
  );
}
