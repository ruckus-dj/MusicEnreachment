import type { Locale } from "../../i18n/types";

const photoLabel = { en: "Photo", ru: "Фото" } as const;

/** Photo supplied by the host for one artist. */
export interface LibraryArtistPhoto {
  src: string;
  /** Optional localized caption for the image. */
  caption?: string;
}

const captionClass =
  "m-0 text-[11px] leading-snug text-[var(--muted)] wrap-anywhere";

export function ArtistPhotoCaption({
  locale,
  photo,
  fallbackCaption,
  className = captionClass,
}: {
  locale: Locale;
  photo: LibraryArtistPhoto;
  /** Localized label used only when the photo itself has no caption. */
  fallbackCaption?: string;
  className?: string;
}) {
  return (
    <p className={className}>
      {photo.caption ?? fallbackCaption ?? photoLabel[locale]}
    </p>
  );
}
