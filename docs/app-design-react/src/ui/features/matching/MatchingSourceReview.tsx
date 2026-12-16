import { useId, useMemo } from "react";
import {
  type MatchingBoardSource,
  MatchingBoardSourceLabel,
} from "./MatchingBoardSourceLabel";
import { MatchingEvidenceInspector } from "./MatchingEvidenceInspector";
import { MatchingSourceSortSelect } from "./MatchingSourceSortSelect";
import {
  MatchingTagCopy,
  type MatchingTags,
  MatchingTagTable,
} from "./MatchingTagTable";
import { readMatchingSourcePath } from "./matchingSourcePath";
import {
  compareSourceFiles,
  type SourceFileSort,
  sourceOrderKey,
} from "./sourceFileOrder";
import type {
  MatchingWorkspaceCandidate,
  MatchingWorkspaceLocale,
  MatchingWorkspacePosition,
} from "./types";

const messages = {
  en: {
    path: "Path",
    duration: "Duration",
    trackNumber: "Track number",
    format: "Format",
    analysis: "Full analysis",
    sampleRate: "Sample rate",
    bitsPerSample: "Bit depth",
    channels: "Channels",
    size: "Size",
    kilohertz: "kHz",
    bits: "bit",
    kilobytes: "kB",
    megabytes: "MB",
    gigabytes: "GB",
    mono: "Mono",
    stereo: "Stereo",
  },
  ru: {
    path: "Путь",
    duration: "Длительность",
    trackNumber: "Номер трека",
    format: "Формат",
    analysis: "Полный анализ",
    sampleRate: "Частота дискретизации",
    bitsPerSample: "Битность",
    channels: "Каналы",
    size: "Размер",
    kilohertz: "кГц",
    bits: "бит",
    kilobytes: "кБ",
    megabytes: "МБ",
    gigabytes: "ГБ",
    mono: "Моно",
    stereo: "Стерео",
  },
};

export type MatchingSourceInspection = MatchingBoardSource & {
  tags?: MatchingTags;
  rawTags?: Record<string, string[] | null>;
  displayTags?: Record<string, string[] | null>;
  analysisHref?: string;
  durationMs?: number;
  format?: string;
  sampleRateHz?: number;
  bitsPerSample?: number;
  channels?: number;
  sizeBytes?: number;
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
  const hasTrackNumbers = sources.some(
    ({ trackNumber }) => trackNumber != null,
  );
  return (
    <section
      data-matching-sources
      aria-labelledby={headingId}
      className="flex h-full min-h-0 min-w-0 flex-col overflow-hidden rounded-xl border border-[var(--line)] bg-[var(--surface)]"
    >
      <header className="flex shrink-0 flex-wrap items-center justify-between gap-x-3 gap-y-1 px-3 py-2">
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
        <ul className="m-0 min-h-0 flex-1 list-none divide-y divide-[var(--line)] overflow-y-auto overscroll-contain border-t border-[var(--line)] p-0">
          {sorted.map((source) => {
            const duration = durationLabel(source.durationMs);
            return (
              <li key={source.id}>
                <button
                  type="button"
                  aria-pressed={selectedId === source.id}
                  onClick={() => onSelect(source.id)}
                  className={`grid min-h-9 w-full cursor-pointer items-baseline gap-x-2 px-3 py-1.5 text-start hover:bg-[var(--raised)] focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-[var(--focus)] aria-pressed:bg-[var(--accent-soft)] ${hasTrackNumbers ? "grid-cols-[3ch_minmax(0,1fr)_auto]" : "grid-cols-[minmax(0,1fr)_auto]"}`}
                >
                  {hasTrackNumbers ? (
                    <span className="text-xs tabular-nums text-[var(--muted)]">
                      {source.trackNumber != null ? (
                        <>
                          <span className="sr-only">
                            {messages[locale].trackNumber}:{" "}
                          </span>
                          {source.trackNumber}
                        </>
                      ) : null}
                    </span>
                  ) : null}
                  <MatchingBoardSourceLabel source={source} compact />
                  {duration ? (
                    <span className="text-xs tabular-nums text-[var(--muted)]">
                      <span className="sr-only">
                        {messages[locale].duration}:{" "}
                      </span>
                      {duration}
                    </span>
                  ) : null}
                </button>
              </li>
            );
          })}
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

export function MatchingFileDetails({
  source,
  position,
  candidate,
  capturedTags,
  locale,
}: {
  source: MatchingSourceInspection;
  position?: MatchingWorkspacePosition;
  candidate?: MatchingWorkspaceCandidate;
  capturedTags?: Record<string, string[] | null>;
  locale: MatchingWorkspaceLocale;
}) {
  const fileNameId = useId();
  const copy = messages[locale];
  const metric = (
    value: number | undefined,
    unit?: string,
    maximumFractionDigits = 3,
  ) =>
    value != null && Number.isFinite(value) && value >= 0
      ? `${new Intl.NumberFormat(locale, { maximumFractionDigits }).format(value)}${unit ? `\u00a0${unit}` : ""}`
      : undefined;
  const name =
    source.fileName ||
    readMatchingSourcePath(source.path)?.fileName ||
    source.label;
  const fileDuration = durationLabel(source.durationMs);
  const trackDuration = durationLabel(position?.durationMs);
  const size = source.sizeBytes;
  const fileSize =
    size == null
      ? undefined
      : size >= 1e9
        ? metric(size / 1e9, copy.gigabytes, 1)
        : size >= 1e6
          ? metric(size / 1e6, copy.megabytes, 1)
          : metric(size / 1e3, copy.kilobytes);
  const rawTags = source.rawTags ?? source.tags;
  const properties: [string, string | undefined][] = [
    [copy.format, source.format],
    [copy.duration, fileDuration],
    [
      copy.sampleRate,
      source.sampleRateHz == null
        ? undefined
        : metric(source.sampleRateHz / 1e3, copy.kilohertz),
    ],
    [copy.bitsPerSample, metric(source.bitsPerSample, copy.bits)],
    [
      copy.channels,
      source.channels === 1
        ? copy.mono
        : source.channels === 2
          ? copy.stereo
          : metric(source.channels),
    ],
    [copy.size, fileSize],
  ];
  const availableProperties = properties.filter(([, value]) => Boolean(value));

  return (
    <section
      aria-labelledby={fileNameId}
      // biome-ignore lint/a11y/noNoninteractiveTabindex: Keyboard users need to scroll the metadata panel independently, even without a link or tags.
      tabIndex={0}
      className="h-full min-h-0 min-w-0 overflow-auto overscroll-contain bg-[var(--surface)] focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-[var(--focus)]"
    >
      <header className="px-3 pb-1.5 text-sm">
        <div className="flex min-h-9 flex-wrap items-center justify-between gap-x-3">
          <strong
            id={fileNameId}
            className="min-w-0 font-semibold wrap-anywhere"
          >
            <bdi>{name}</bdi>
          </strong>
          <div className="ms-auto flex flex-wrap items-center justify-end gap-x-3">
            <MatchingTagCopy
              key={source.id}
              locale={locale}
              rawTags={rawTags}
              displayTags={source.displayTags}
            />
            {source.analysisHref ? (
              <a
                href={source.analysisHref}
                className="inline-flex min-h-9 items-center rounded text-xs font-medium text-[var(--accent)] underline underline-offset-3 focus-visible:outline-2 focus-visible:outline-[var(--focus)]"
              >
                {copy.analysis}
              </a>
            ) : null}
          </div>
        </div>
        {source.path ? (
          <p className="m-0 select-text text-xs text-[var(--muted)] wrap-anywhere">
            <span className="sr-only">{copy.path}: </span>
            <bdi>{source.path}</bdi>
          </p>
        ) : null}
        {availableProperties.length ? (
          <dl className="mt-0.5 flex flex-wrap gap-x-1.5 text-xs tabular-nums">
            {availableProperties.map(([label, value], index) => (
              <div key={label} className="flex items-baseline gap-x-1.5">
                <dt className="sr-only">{label}</dt>
                <dd className="m-0">
                  {index ? (
                    <span
                      aria-hidden="true"
                      className="me-1.5 text-[var(--muted)]"
                    >
                      ·
                    </span>
                  ) : null}
                  <bdi>{value}</bdi>
                </dd>
              </div>
            ))}
          </dl>
        ) : null}
      </header>
      <MatchingTagTable
        key={source.id}
        locale={locale}
        position={position}
        duration={
          trackDuration
            ? { label: copy.duration, file: fileDuration, track: trackDuration }
            : undefined
        }
        rawTags={rawTags}
        displayTags={source.displayTags}
        sticky
      />
      {candidate && position && (
        <details key={position.track_id} className="p-3 text-sm">
          <summary className="cursor-pointer font-medium">
            {locale === "ru"
              ? "Оценка автоматического сопоставления"
              : "Automatic match assessment"}
          </summary>
          <MatchingEvidenceInspector
            candidate={candidate}
            position={position}
            rawTags={capturedTags}
            locale={locale}
          />
        </details>
      )}
    </section>
  );
}
