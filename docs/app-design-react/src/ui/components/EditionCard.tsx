import type { Locale } from "../i18n/types";

export type EditionInfo = {
  title: string;
  provider: string;
  artist?: string;
  year?: string;
  country?: string;
  catalog?: string;
  href?: string;
  trackCount?: number;
  mediaCount?: number;
  disambiguation?: string;
};

export function editionLabel(info: EditionInfo) {
  return [info.provider, info.artist, info.title].filter(Boolean).join(" · ");
}

export function editionDetails(info: EditionInfo) {
  return [info.year, info.country, info.catalog].filter(Boolean).join(" · ");
}

export function EditionCard({
  edition,
  locale,
  details,
  showProvider = true,
}: {
  edition: EditionInfo;
  locale: Locale;
  details?: readonly string[];
  showProvider?: boolean;
}) {
  const ru = locale === "ru";
  const {
    title,
    provider,
    artist,
    trackCount,
    mediaCount,
    href,
    disambiguation,
  } = edition;
  const facts =
    details ??
    [
      editionDetails(edition),
      trackCount !== undefined &&
        (ru ? "Треков" : "Tracks") + " · " + trackCount,
      mediaCount !== undefined &&
        (ru ? "Дисков" : "Discs") + " · " + mediaCount,
    ].filter(Boolean);
  return (
    <div className="min-w-0 flex-1 wrap-anywhere">
      <p className="m-0 font-medium">
        <span>{title}</span>
        {disambiguation && (
          <span className="ml-1 text-sm font-normal text-[var(--muted)]">
            ({disambiguation})
          </span>
        )}
      </p>
      <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-sm">
        {showProvider && (
          <span className="rounded border border-[var(--line)] bg-[var(--raised)] px-1.5 py-0.5 text-xs text-[var(--muted)]">
            {provider}
          </span>
        )}
        {artist && (
          <span>
            {ru ? "Исполнитель: " : "Artist: "}
            {artist}
          </span>
        )}
      </div>
      {facts.length > 0 && (
        <p className="mt-1 mb-0 text-xs text-[var(--muted)]">
          {facts.join(" · ")}
        </p>
      )}
      {href && (
        <a
          className="text-sm underline underline-offset-2"
          href={href}
          target="_blank"
          rel="noopener noreferrer"
        >
          {ru ? "Открыть издание в " : "Open edition in "}
          {provider}
        </a>
      )}
    </div>
  );
}
