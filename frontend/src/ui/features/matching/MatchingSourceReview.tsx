import { useId, useMemo } from "react";
import {
  type MatchingBoardSource,
  MatchingBoardSourceLabel,
} from "./MatchingBoardSourceLabel";
import { CapturedTagsInspector } from "./MatchingEvidenceInspector";
import { MatchingSourceSortSelect } from "./MatchingSourceSortSelect";
import {
  compareSourceFiles,
  type SourceFileSort,
  sourceOrderKey,
} from "./sourceFileOrder";
import type { MatchingWorkspaceLocale } from "./types";

type Tags = Record<string, readonly string[] | null>;

const fields = {
  title: ["TITLE"],
  artist: ["ARTIST"],
  album: ["ALBUM"],
  albumArtist: ["ALBUMARTIST", "ALBUM ARTIST", "ALBUM_ARTIST"],
  date: ["DATE", "YEAR", "ALBUMDATE"],
  disc: ["DISCNUMBER", "DISC", "DISC NUMBER", "DISC_NUMBER", "PARTNUMBER"],
  track: ["TRACKNUMBER", "TRACK", "TRACK NUMBER", "TRACK_NUMBER"],
  genre: ["GENRE"],
} as const;

const messages = {
  en: {
    title: "Title",
    artist: "Artist",
    album: "Album",
    albumArtist: "Album artist",
    date: "Date",
    disc: "Disc",
    track: "Track",
    genre: "Genre",
    path: "Path",
    duration: "Duration",
    format: "Format",
  },
  ru: {
    title: "Название",
    artist: "Исполнитель",
    album: "Альбом",
    albumArtist: "Исполнитель альбома",
    date: "Дата",
    disc: "Диск",
    track: "Трек",
    genre: "Жанр",
    path: "Путь",
    duration: "Длительность",
    format: "Формат",
  },
};

function readTags(tags: Tags | undefined) {
  const entries = new Map(
    Object.entries(tags ?? {}).map(([key, values]) => [
      key.trim().toUpperCase(),
      values,
    ]),
  );
  return (key: keyof typeof fields) =>
    fields[key]
      .map((alias) =>
        entries
          .get(alias)
          ?.map((value) => value.trim())
          .filter(Boolean)
          .join(", "),
      )
      .find(Boolean);
}

export type MatchingSourceInspection = MatchingBoardSource & {
  tags?: Tags;
  rawTags?: Record<string, string[] | null>;
  displayTags?: Record<string, string[] | null>;
  analysisHref?: string;
  durationMs?: number;
  format?: string;
};

export function MatchingSourceList({
  heading,
  emptyText,
  sources,
  selectedId,
  onSelect,
  locale,
  sort,
  onSortChange,
  hidden,
}: {
  heading: string;
  emptyText: string;
  sources: readonly MatchingBoardSource[];
  selectedId?: string;
  onSelect: (id: string) => void;
  locale: MatchingWorkspaceLocale;
  sort: SourceFileSort;
  onSortChange: (sort: SourceFileSort) => void;
  hidden?: boolean;
}) {
  const headingId = useId();
  const sorted = useMemo(() => {
    const collator = new Intl.Collator(locale, {
      numeric: true,
      sensitivity: "base",
    });
    return [...sources].sort((a, b) =>
      compareSourceFiles(sourceOrderKey(a), sourceOrderKey(b), sort, collator),
    );
  }, [sources, locale, sort]);
  return (
    <section
      data-matching-sources
      aria-labelledby={headingId}
      className="min-w-0 overflow-hidden rounded-xl border border-[var(--line)] bg-[var(--surface)]"
    >
      <header className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 px-4 py-2">
        <h2 id={headingId} className="text-sm font-semibold">
          {heading}{" "}
          <span className="font-normal text-[var(--muted)]">
            · {sources.length}
          </span>
        </h2>
        {sources.length > 1 ? (
          <MatchingSourceSortSelect
            locale={locale}
            value={sort}
            onChange={onSortChange}
            hidden={hidden}
          />
        ) : null}
      </header>
      {sorted.length ? (
        <ul className="m-0 max-h-[clamp(15rem,42dvh,34rem)] list-none divide-y divide-[var(--line)] overflow-y-auto border-t border-[var(--line)] p-0">
          {sorted.map((source) => (
            <li key={source.id}>
              <button
                type="button"
                aria-pressed={selectedId === source.id}
                onClick={() => onSelect(source.id)}
                className="block w-full cursor-pointer px-4 py-2.5 text-start hover:bg-[var(--raised)] focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-[var(--focus)] aria-pressed:bg-[var(--accent-soft)]"
              >
                <MatchingBoardSourceLabel source={source} />
              </button>
            </li>
          ))}
        </ul>
      ) : (
        <p className="px-4 pb-3 text-sm text-[var(--muted)]">{emptyText}</p>
      )}
    </section>
  );
}

function durationLabel(ms?: number) {
  if (ms === undefined || !Number.isFinite(ms) || ms < 0) return undefined;
  const seconds = Math.round(ms / 1000);
  const hours = Math.floor(seconds / 3600);
  const minutes = `${Math.floor(seconds / 60) % 60}`;
  const remainder = `${seconds % 60}`.padStart(2, "0");
  return hours
    ? `${hours}:${minutes.padStart(2, "0")}:${remainder}`
    : `${minutes}:${remainder}`;
}

export function MatchingSourceDetails({
  source,
  locale,
  showOriginals,
}: {
  source: MatchingSourceInspection;
  locale: MatchingWorkspaceLocale;
  showOriginals: boolean;
}) {
  const copy = messages[locale];
  const tag = readTags(source.tags);
  const fields: [string, string | undefined][] = [
    [copy.title, tag("title") || source.fileName || source.label],
    [copy.artist, tag("artist")],
    [copy.album, tag("album")],
    [copy.albumArtist, tag("albumArtist")],
    [copy.date, tag("date")],
    [copy.disc, tag("disc")],
    [copy.track, tag("track")],
    [copy.genre, tag("genre")],
    [copy.duration, durationLabel(source.durationMs)],
    [copy.format, source.format],
  ];
  return (
    <>
      <dl className="m-0 grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1 text-sm xl:grid-cols-[auto_minmax(0,1fr)_auto_minmax(0,1fr)]">
        {fields.map(([label, value]) =>
          value ? (
            <div key={label} className="contents">
              <dt className="text-[var(--muted)]">{label}</dt>
              <dd className="m-0 wrap-anywhere">
                <bdi>{value}</bdi>
              </dd>
            </div>
          ) : null,
        )}
        {source.path ? (
          <div className="contents">
            <dt className="col-start-1 text-[var(--muted)]">{copy.path}</dt>
            <dd className="m-0 col-start-2 col-end-[-1] wrap-anywhere">
              <bdi>{source.path}</bdi>
            </dd>
          </div>
        ) : null}
      </dl>
      {showOriginals ? (
        <CapturedTagsInspector
          locale={locale}
          rawTags={source.rawTags}
          displayTags={source.displayTags}
          lazy
        />
      ) : null}
    </>
  );
}
