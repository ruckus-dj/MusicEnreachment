import { useState } from "react";
import { useCoverFileURL } from "./useCoverFileURL";

const paletteClass =
  "data-[palette=forest]:bg-[color-mix(in_srgb,#486d59_14%,var(--raised))] data-[palette=dusk]:bg-[color-mix(in_srgb,#676e95_14%,var(--raised))] data-[palette=sand]:bg-[color-mix(in_srgb,#aa905f_16%,var(--raised))] data-[palette=slate]:bg-[color-mix(in_srgb,#4c717e_14%,var(--raised))]";
const tileClass = `relative grid flex-none place-items-center overflow-hidden rounded-lg border border-[var(--line)] bg-[var(--raised)] text-[var(--ink)] ${paletteClass}`;
const sizeClass = {
  compact: "size-12 max-[600px]:size-10",
  row: "size-12 min-[1280px]:size-[72px]",
  /** Artist edition summary: 96 px on phones, 104 px on desktop. */
  summary: "size-24 min-[1200px]:size-26",
  hero: "size-[104px]",
  feature: "size-40",
} as const;
const titleSizeClass = {
  compact: "text-sm",
  row: "text-sm min-[1280px]:text-lg",
  summary: "text-base min-[1200px]:text-lg",
  hero: "text-2xl",
  feature: "text-3xl",
} as const;
const fitClass = {
  cover: "object-cover",
  contain: "object-contain",
} as const;

type ArtworkSize = keyof typeof sizeClass;
type ArtworkFit = keyof typeof fitClass;

export function LibraryEditionArtwork({
  title,
  palette = "clay",
  imageSrc,
  imageFile,
  imageAlt,
  size = "compact",
  fit = "cover",
  backdrop = false,
}: {
  title: string;
  palette?: string;
  imageSrc?: string;
  imageFile?: File;
  imageAlt?: string;
  /** Keeps every existing caller on the original compact tile. */
  size?: ArtworkSize;
  /** `contain` keeps the whole foreground artwork inside the square. */
  fit?: ArtworkFit;
  /**
   * Adds a decorative, clipped continuation of the image behind the tile.
   * The layer follows the tile's own load failure, so a broken cover leaves
   * only the initial fallback.
   */
  backdrop?: boolean;
}) {
  const [failedImage, setFailedImage] = useState<string>();
  const fileSrc = useCoverFileURL(imageFile);
  const candidate = imageFile ? fileSrc : imageSrc;
  const visibleImage =
    candidate && candidate !== failedImage ? candidate : undefined;

  return (
    <>
      {backdrop && visibleImage ? (
        <span
          aria-hidden="true"
          data-artwork-backdrop-layer=""
          className="pointer-events-none absolute inset-0 z-0 overflow-hidden [mask-image:linear-gradient(to_bottom,black_38%,transparent_92%)]"
        >
          <img
            src={visibleImage}
            alt=""
            aria-hidden="true"
            loading="lazy"
            referrerPolicy="no-referrer"
            onError={() => setFailedImage(visibleImage)}
            data-artwork-backdrop=""
            className="size-full scale-125 object-cover opacity-40 blur-2xl saturate-[.85]"
          />
        </span>
      ) : null}
      <span
        aria-hidden={visibleImage && imageAlt ? undefined : true}
        className={`${tileClass} ${sizeClass[size]} ${backdrop ? "z-[1]" : ""}`}
        data-palette={palette}
        data-artwork-size={size}
      >
        {!visibleImage ? (
          <span
            aria-hidden="true"
            className={`${titleSizeClass[size]} font-semibold uppercase text-[var(--muted)]`}
          >
            {title.trim().slice(0, 1).toLocaleUpperCase() || "M"}
          </span>
        ) : null}
        {visibleImage ? (
          <img
            key={visibleImage}
            src={visibleImage}
            alt={imageAlt ?? ""}
            loading="lazy"
            referrerPolicy="no-referrer"
            onError={() => setFailedImage(visibleImage)}
            className={`absolute inset-0 size-full bg-[var(--raised)] ${fitClass[fit]}`}
          />
        ) : null}
      </span>
    </>
  );
}
