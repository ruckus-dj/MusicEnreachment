import { useState } from "react";
import type {
  MatchingWorkspaceLocale,
  MatchingWorkspacePosition,
} from "./types";

export type MatchingTags = Record<string, readonly string[] | null>;

const matchingTagFields = {
  title: ["TITLE"],
  artist: ["ARTIST"],
  album: ["ALBUM"],
  albumArtist: ["ALBUMARTIST", "ALBUM ARTIST", "ALBUM_ARTIST"],
  date: ["DATE", "YEAR", "ALBUMDATE"],
  disc: ["DISCNUMBER", "DISC", "DISC NUMBER", "DISC_NUMBER", "PARTNUMBER"],
  track: ["TRACKNUMBER", "TRACK", "TRACK NUMBER", "TRACK_NUMBER"],
  genre: ["GENRE"],
} as const;

const priority = new Map<string, number>(
  Object.values(matchingTagFields).flatMap((aliases, index) =>
    aliases.map((alias) => [alias, index] as const),
  ),
);
const normalizedKey = (key: string) => key.trim().toUpperCase();
const cell = "px-2 py-1! align-top text-start wrap-anywhere sm:px-3";
const tagAction =
  "inline-flex min-h-9 items-center rounded text-xs font-medium text-[var(--accent)] underline underline-offset-3 focus-visible:outline-2 focus-visible:outline-[var(--focus)]";

const messages = {
  en: {
    tags: "File tags",
    field: "Field",
    file: "File value",
    track: "Track value",
    selectedTrack: "Selected track",
    corrected: "Corrected",
    original: "Original values",
    different: "Differs",
    noTags: "No file tags available.",
    emptyValue: "Empty value",
    copy: "Copy tags",
    copied: "Copied",
    copyError: "Couldn’t copy. Select the values to copy them.",
    missing: "Not available",
  },
  ru: {
    tags: "Теги файла",
    field: "Поле",
    file: "Значение файла",
    track: "Значение трека",
    selectedTrack: "Выбранный трек",
    corrected: "Исправлено",
    original: "Исходные значения",
    different: "Отличается",
    noTags: "Нет доступных тегов файла.",
    emptyValue: "Пустое значение",
    copy: "Копировать теги",
    copied: "Скопировано",
    copyError:
      "Не удалось скопировать. Выделите значения и скопируйте их вручную.",
    missing: "Нет данных",
  },
};

function tagKeys(rawTags?: MatchingTags, displayTags?: MatchingTags) {
  return new Set([
    ...Object.keys(rawTags ?? {}),
    ...Object.keys(displayTags ?? {}),
  ]);
}

function tagRows(
  keys: Set<string>,
  locale: MatchingWorkspaceLocale,
  rawTags?: MatchingTags,
  displayTags?: MatchingTags,
) {
  return [...keys]
    .sort(
      (a, b) =>
        (priority.get(normalizedKey(a)) ?? priority.size) -
          (priority.get(normalizedKey(b)) ?? priority.size) ||
        a.localeCompare(b, locale),
    )
    .map((key) => {
      const original =
        rawTags && Object.hasOwn(rawTags, key) ? rawTags[key] : undefined;
      const displayed =
        displayTags && Object.hasOwn(displayTags, key)
          ? displayTags[key]
          : original;
      const corrected =
        (original?.length ?? 0) !== (displayed?.length ?? 0) ||
        Boolean(displayed?.some((value, i) => value !== original?.[i]));
      return { key, original, displayed, corrected };
    });
}

export function MatchingTagCopy({
  rawTags,
  displayTags,
  locale,
}: {
  rawTags?: MatchingTags;
  displayTags?: MatchingTags;
  locale: MatchingWorkspaceLocale;
}) {
  const [copyStatus, setCopyStatus] = useState<"copied" | "copyError">();
  const copy = messages[locale];
  if (
    !Object.keys(rawTags ?? {}).length &&
    !Object.keys(displayTags ?? {}).length
  )
    return null;
  return (
    <>
      <button
        type="button"
        className={`${tagAction} cursor-pointer`}
        onClick={async () => {
          const text = tagRows(
            tagKeys(rawTags, displayTags),
            locale,
            rawTags,
            displayTags,
          )
            .map(({ key, original, displayed, corrected }) =>
              corrected
                ? `${key}: ${displayed?.join("\n") ?? ""}\n${copy.original}: ${original?.join("\n") ?? ""}`
                : `${key}: ${original?.join("\n") ?? ""}`,
            )
            .join("\n");
          try {
            await navigator.clipboard.writeText(text);
            setCopyStatus("copied");
          } catch {
            setCopyStatus("copyError");
          }
        }}
      >
        {copy.copy}
      </button>
      <span
        role="status"
        className={copyStatus ? "text-xs text-[var(--muted)]" : "sr-only"}
      >
        {copyStatus ? copy[copyStatus] : null}
      </span>
    </>
  );
}

function Values({
  values,
  copy,
}: {
  values?: readonly string[] | null;
  copy: (typeof messages)[MatchingWorkspaceLocale];
}) {
  if (!values?.length)
    return (
      <span className="text-[var(--muted)]">
        <span aria-hidden="true">—</span>
        <span className="sr-only">{copy.missing}</span>
      </span>
    );
  const occurrences = new Map<string, number>();
  return (
    <ul className="m-0 list-none space-y-0.5 p-0">
      {values.map((value) => {
        const occurrence = (occurrences.get(value) ?? 0) + 1;
        occurrences.set(value, occurrence);
        return (
          <li key={`${occurrence}:${value}`}>
            {value ? (
              <bdi className="whitespace-pre-wrap">{value}</bdi>
            ) : (
              <span className="text-[var(--muted)]">{copy.emptyValue}</span>
            )}
          </li>
        );
      })}
    </ul>
  );
}

function trackValues(
  position: MatchingWorkspacePosition | undefined,
  keys: Set<string>,
) {
  if (!position) return new Map<string, string>();
  const values = new Map<string, string>();
  const add = (aliases: readonly string[], value?: string | null) => {
    if (!value) return;
    const matchingKeys = [...keys].filter((key) =>
      aliases.includes(normalizedKey(key)),
    );
    for (const key of matchingKeys.length ? matchingKeys : [aliases[0]]) {
      keys.add(key);
      values.set(key, value);
    }
  };
  add(matchingTagFields.title, position.title);
  add(matchingTagFields.artist, position.artist);
  add(matchingTagFields.disc, String(position.medium + 1));
  add(matchingTagFields.track, position.displayed_number);
  return values;
}

export function MatchingTagTable({
  rawTags,
  displayTags,
  position,
  duration,
  locale,
  sticky = false,
}: {
  rawTags?: MatchingTags;
  displayTags?: MatchingTags;
  position?: MatchingWorkspacePosition;
  duration?: { label: string; file?: string; track: string };
  locale: MatchingWorkspaceLocale;
  sticky?: boolean;
}) {
  const copy = messages[locale];
  const keys = tagKeys(rawTags, displayTags);
  const track = trackValues(position, keys);
  if (!keys.size)
    return (
      <p className="px-3 py-2 text-sm text-[var(--muted)]">{copy.noTags}</p>
    );

  const rows = tagRows(keys, locale, rawTags, displayTags);

  return (
    <table className="w-full table-fixed border-separate border-spacing-0 text-sm leading-5 tabular-nums">
      <caption className="sr-only">{copy.tags}</caption>
      <thead
        className={`${sticky ? "sticky top-0 z-10 " : ""}bg-[var(--raised)] text-xs text-[var(--muted)]`}
      >
        <tr>
          <th
            scope="col"
            className={`${cell} w-[30%] border-y border-[var(--line)] font-medium sm:w-1/4`}
          >
            {copy.field}
          </th>
          <th
            scope="col"
            className={`${cell} border-y border-[var(--line)] font-medium`}
          >
            {copy.file}
          </th>
          {position ? (
            <th
              scope="col"
              className={`${cell} w-1/3 border-y border-[var(--line)] font-medium`}
            >
              <span className="sr-only">{copy.track} — </span>
              <span className="block truncate" title={position.title}>
                {copy.selectedTrack}
                {position.displayed_number
                  ? ` ${position.displayed_number}`
                  : ""}
                {position.title ? (
                  <>
                    {" "}
                    · <bdi>{position.title}</bdi>
                  </>
                ) : null}
              </span>
            </th>
          ) : null}
        </tr>
      </thead>
      <tbody className="select-text">
        {rows.map(({ key, original, displayed, corrected }) => {
          return (
            <ComparisonRow
              key={key}
              label={key}
              original={original}
              displayed={displayed}
              corrected={corrected}
              target={track.get(key)}
              compare={Boolean(position)}
              copy={copy}
            />
          );
        })}
        {duration ? (
          <ComparisonRow
            label={duration.label}
            displayed={duration.file ? [duration.file] : undefined}
            target={duration.track}
            compare
            copy={copy}
          />
        ) : null}
      </tbody>
    </table>
  );
}

function ComparisonRow({
  label,
  original,
  displayed,
  corrected,
  target,
  compare,
  copy,
}: {
  label: string;
  original?: readonly string[] | null;
  displayed?: readonly string[] | null;
  corrected?: boolean;
  target?: string;
  compare: boolean;
  copy: (typeof messages)[MatchingWorkspaceLocale];
}) {
  const differs =
    target != null &&
    displayed?.length &&
    (displayed.length !== 1 ||
      displayed[0].normalize("NFC").trim() !== target.normalize("NFC").trim());
  return (
    <tr>
      <th
        scope="row"
        className={`${cell} border-b border-[var(--line)] font-medium`}
      >
        <bdi>{label}</bdi>
      </th>
      <td className={`${cell} border-b border-[var(--line)]`}>
        <div className="flex flex-wrap items-baseline gap-x-2">
          <Values values={displayed} copy={copy} />
          {corrected ? (
            <span className="text-xs font-medium text-[var(--accent)]">
              {copy.corrected}
            </span>
          ) : null}
        </div>
        {corrected ? (
          <div className="mt-0.5 flex flex-wrap items-baseline gap-x-2 text-xs text-[var(--muted)]">
            <span>{copy.original}</span>
            <Values values={original} copy={copy} />
          </div>
        ) : null}
      </td>
      {compare ? (
        <td
          className={`${cell} border-b border-[var(--line)] ${differs ? "bg-[var(--warning-soft)]" : ""}`}
        >
          <div className="flex flex-wrap items-baseline gap-x-2">
            <Values
              values={target == null ? undefined : [target]}
              copy={copy}
            />
            {differs ? (
              <span className="text-xs font-medium text-[var(--warning)]">
                {copy.different}
              </span>
            ) : null}
          </div>
        </td>
      ) : null}
    </tr>
  );
}
