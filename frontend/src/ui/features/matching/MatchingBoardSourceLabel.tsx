import {
  matchingBoardClass,
  matchingBoardClasses,
} from "./matchingBoardStyles";
import { readMatchingSourcePath } from "./matchingSourcePath";
import type { MatchingWorkspaceLocale, MatchingWorkspaceSource } from "./types";

export type MatchingBoardSource = MatchingWorkspaceSource & {
  music?: {
    title?: string;
    artist?: string;
    album?: string;
    date?: string;
  };
};

function sourceFileName(source: MatchingBoardSource) {
  return source.fileName ?? readMatchingSourcePath(source.path)?.fileName;
}

function comparable(text: string) {
  return text.normalize("NFC").trim().replace(/\s+/g, " ").toLowerCase();
}

export function MatchingBoardSourceLabel({
  source,
  id,
}: {
  source: MatchingBoardSource;
  id?: string;
}) {
  const fileName = sourceFileName(source);
  const { title, artist, album, date } = source.music ?? {};
  const name = title || fileName || source.label;
  const track =
    source.trackNumber == null
      ? undefined
      : [source.discNumber, source.trackNumber].filter(Boolean).join(".");
  const artistText =
    artist && comparable(artist) !== comparable(name) ? artist : undefined;
  const albumLine = [album, date].filter(Boolean).join(" · ");
  const secondaryFileName =
    title &&
    fileName &&
    comparable(fileName) !== comparable(title) &&
    comparable(fileName.replace(/\.[^.]+$/, "")) !== comparable(title)
      ? fileName
      : undefined;

  return (
    <span id={id} className="block min-w-0 max-w-full [overflow-wrap:anywhere]">
      <span className="flex items-baseline gap-2 text-sm leading-5">
        {track ? (
          <span className="shrink-0 text-xs tabular-nums text-[var(--muted)]">
            {track}
          </span>
        ) : null}
        <span className="min-w-0">
          <strong className="font-semibold" dir="auto">
            {name}
          </strong>
          {artistText ? (
            <span className="text-[var(--muted)]">
              {" · "}
              <bdi>{artistText}</bdi>
            </span>
          ) : null}
        </span>
      </span>
      {albumLine || source.detail ? (
        <span
          className="block text-xs leading-5 text-[var(--muted)]"
          dir="auto"
        >
          {albumLine || source.detail}
        </span>
      ) : null}
      {secondaryFileName ? (
        <span
          className="block text-xs leading-5 text-[var(--muted)]"
          dir="auto"
        >
          {secondaryFileName}
        </span>
      ) : null}
    </span>
  );
}

export function MatchingBoardSourcePath({
  source,
  locale,
}: {
  source: MatchingBoardSource;
  locale: MatchingWorkspaceLocale;
}) {
  const fileName = sourceFileName(source);
  if (!source.path || (!source.music?.title && source.path === fileName)) {
    return null;
  }
  return (
    <details className="col-span-full min-w-0 text-xs leading-5 text-[var(--muted)]">
      <summary
        className={matchingBoardClasses(
          "w-fit cursor-pointer rounded hover:text-[var(--ink)]",
          matchingBoardClass.focusRing,
        )}
      >
        {locale === "ru" ? "Путь к файлу" : "File path"}
      </summary>
      <p className="m-0 select-text [overflow-wrap:anywhere]" dir="auto">
        {source.path}
      </p>
    </details>
  );
}
