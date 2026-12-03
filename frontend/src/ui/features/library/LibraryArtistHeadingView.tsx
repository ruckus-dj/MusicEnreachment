import { useState } from "react";
import { Checkbox } from "react-aria-components";
import { AppIcon } from "../../components/AppIcon";
import {
  ArtistPhotoCaption,
  type LibraryArtistPhoto,
} from "./LibraryArtistPhoto";
import { MusicBrainzSourceLink } from "./MusicBrainzSourceLink";

type Locale = "en" | "ru";

const monogramTileClass =
  "relative grid size-[72px] flex-none place-items-center overflow-hidden rounded-xl border border-[var(--line)] bg-[var(--raised)] text-[var(--muted)] sm:size-24";
const photoTileClass =
  "relative size-24 flex-none overflow-hidden rounded-xl sm:size-32";
const paletteTileClass =
  "data-[palette=forest]:bg-[color-mix(in_srgb,#486d59_16%,var(--raised))] data-[palette=dusk]:bg-[color-mix(in_srgb,#676e95_16%,var(--raised))] data-[palette=sand]:bg-[color-mix(in_srgb,#aa905f_18%,var(--raised))] data-[palette=slate]:bg-[color-mix(in_srgb,#4c717e_16%,var(--raised))]";

const copy = {
  en: {
    releases: ["release", "releases", "releases"],
    positions: ["position", "positions", "positions"],
    withAudio: "with audio",
    published: "published",
    missing: "releases without an edition",
    local: "in the library",
    complete: "Complete MusicBrainz discography saved locally.",
    performer: "Performer",
    select: (name: string) => `Select all positions by ${name}`,
  },
  ru: {
    releases: ["релиз", "релиза", "релизов"],
    positions: ["позиция", "позиции", "позиций"],
    withAudio: "с аудио",
    published: "опубликовано",
    missing: "альбомов без издания",
    local: "в медиатеке",
    complete: "Полная дискография MusicBrainz сохранена локально.",
    performer: "Исполнитель",
    select: (name: string) => `Выбрать все позиции артиста ${name}`,
  },
} as const;

export function LibraryArtistHeadingView({
  locale,
  name,
  disambiguation,
  genres,
  palette = "clay",
  photo,
  providerHref,
  count,
  discographyComplete,
  selection,
}: {
  locale: Locale;
  name: string;
  disambiguation?: string | null;
  genres: readonly string[];
  palette?: string;
  /** Optional credited portrait; a compact monogram is the fallback. */
  photo?: LibraryArtistPhoto | null;
  /** Exact MusicBrainz artist link, when the local artist is linked. */
  providerHref?: string;
  count: {
    releases: number;
    positions: number;
    published: number;
    available?: number;
    missing?: number;
    local?: number;
  };
  discographyComplete?: boolean;
  selection?: {
    total: number;
    selected: number;
    onChange?: (value: boolean) => void;
  };
}) {
  const [failedPhotoSrc, setFailedPhotoSrc] = useState<string>();
  const text = copy[locale];
  const visiblePhoto =
    photo && photo.src !== failedPhotoSrc ? photo : undefined;
  const formatter = new Intl.NumberFormat(locale);
  const pluralRules = new Intl.PluralRules(locale);
  const quantity = (
    value: number,
    forms: readonly [string, string, string],
  ) => {
    const plural = pluralRules.select(value);
    return `${formatter.format(value)} ${forms[plural === "one" ? 0 : plural === "few" ? 1 : 2]}`;
  };
  const checked = Boolean(
    selection?.total && selection.selected === selection.total,
  );
  const mixed = Boolean(selection?.selected && !checked);

  return (
    <header className="relative mb-5 flex min-w-0 items-start gap-4 overflow-hidden rounded-xl border border-[var(--line)] bg-[var(--surface)] px-4 py-4 sm:gap-5 sm:px-5 sm:py-5">
      <div
        data-palette={palette}
        data-artist-portrait={visiblePhoto ? "photo" : "monogram"}
        className={
          visiblePhoto
            ? photoTileClass
            : `${monogramTileClass} ${paletteTileClass}`
        }
      >
        {visiblePhoto ? (
          <img
            key={visiblePhoto.src}
            src={visiblePhoto.src}
            alt=""
            aria-hidden="true"
            loading="lazy"
            referrerPolicy="no-referrer"
            onError={() => setFailedPhotoSrc(visiblePhoto.src)}
            className="size-full object-cover object-[50%_22%] [mask-image:linear-gradient(to_right,black_84%,transparent)]"
          />
        ) : (
          <span
            aria-hidden="true"
            className="text-2xl font-semibold uppercase text-[var(--muted)] sm:text-3xl"
          >
            {name.trim().slice(0, 1).toLocaleUpperCase(locale)}
          </span>
        )}
        {selection && (
          <Checkbox
            aria-label={text.select(name)}
            className="group absolute top-1.5 left-1.5 z-10 grid size-7 cursor-pointer place-items-center rounded-md border border-[var(--line)] bg-[var(--surface)] shadow-[0_1px_2px_rgb(0_0_0/0.18)] data-[disabled]:cursor-default data-[disabled]:opacity-45 data-[focus-visible]:outline-2 data-[focus-visible]:outline-[var(--accent)] data-[focus-visible]:outline-offset-2"
            isSelected={checked}
            isIndeterminate={mixed}
            isDisabled={!selection.total || !selection.onChange}
            onChange={selection.onChange}
          >
            <span
              aria-hidden="true"
              className="grid size-4 place-items-center rounded border border-[var(--control)] bg-[var(--surface)] text-[var(--button-text)] group-data-[selected]:border-[var(--accent)] group-data-[selected]:bg-[var(--accent)] group-data-[indeterminate]:border-[var(--accent)] group-data-[indeterminate]:bg-[var(--accent)]"
            >
              {checked ? (
                <AppIcon name="check" className="size-3" />
              ) : mixed ? (
                <span className="h-0.5 w-2 rounded bg-[var(--surface)]" />
              ) : null}
            </span>
          </Checkbox>
        )}
      </div>
      <div className="grid min-w-0 flex-1 content-start gap-1.5">
        <h1
          id="artist-title"
          className="m-0 text-[26px]/[1.2] font-semibold tracking-[-.02em] wrap-anywhere"
        >
          {name}
        </h1>
        {disambiguation && (
          <p className="m-0 text-sm text-[var(--muted)] wrap-anywhere">
            {disambiguation}
          </p>
        )}
        <p className="m-0 text-sm font-medium text-[var(--ink)] wrap-anywhere">
          {genres.length ? genres.join(", ") : text.performer}
        </p>
        <p className="m-0 text-sm text-[var(--muted)] max-sm:col-span-full">
          {quantity(count.releases, text.releases)} ·{" "}
          {quantity(count.positions, text.positions)}
          {count.available !== undefined &&
            ` · ${text.withAudio}: ${formatter.format(count.available)}`}
          {` · ${formatter.format(count.published)} ${text.published}`}
          {count.missing !== undefined &&
            ` · ${formatter.format(count.missing)} ${text.missing}`}
          {count.local !== undefined &&
            ` · ${formatter.format(count.local)} ${text.local}`}
        </p>
        <MusicBrainzSourceLink href={providerHref} locale={locale} />
        {discographyComplete && (
          <p className="m-0 text-xs text-[var(--muted)]">{text.complete}</p>
        )}
        {visiblePhoto && (
          <ArtistPhotoCaption locale={locale} photo={visiblePhoto} />
        )}
      </div>
    </header>
  );
}
