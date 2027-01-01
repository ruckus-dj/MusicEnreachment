import { useId } from "react";
import { setupMessages } from "./setupMessages";

type SetupSummaryLocale = "en" | "ru";

interface SetupSummaryStatus {
  healthy: boolean;
  problems: readonly string[];
}

interface SetupSummaryPublicationValues {
  directory: string;
  format: string;
  autoCompleteAlbums?: boolean;
  removeSources?: boolean;
}

export type SetupSummaryTool =
  | { state: "loading" | "unknown" }
  | { state: "ready"; version: string }
  | { state: "notReady"; installationState: string };

interface SetupSummaryToolsValues {
  ffmpeg: SetupSummaryTool;
  fpcalc: SetupSummaryTool;
  notice?: string;
}

interface SetupSummaryMetadataValues {
  musicbrainz: { verified: boolean; endpoint?: string };
  lrclibEnabled?: boolean;
  acoustID?: "verified" | "unverified" | "incomplete" | "missing";
  genreCatalogReady?: boolean;
}

interface SetupSummaryTechnicalValues {
  platform?: string;
  toolsDirectory: string;
  musicbrainzCheckedAt?: string;
  ffmpegCheckedAt?: string;
  fpcalcCheckedAt?: string;
}

interface SetupSummaryValues {
  publication: SetupSummaryPublicationValues;
  tools?: SetupSummaryToolsValues;
  metadata?: SetupSummaryMetadataValues;
  technical?: SetupSummaryTechnicalValues;
  showNextStep?: boolean;
}

interface SetupSummaryViewProps {
  locale: SetupSummaryLocale;
  status: SetupSummaryStatus;
  values: SetupSummaryValues;
}

const copyByLocale = {
  en: {
    readyTitle: "Ready to use",
    needsAttention: "Needs attention",
    notReadyIntro: "Setup is not ready yet:",
    serverNotReady: "The server reports that setup is not ready.",
    publication: "Publication",
    serverDirectory: "Server directory",
    format: "Publication format",
    formats: {
      source: "Source format",
      mka: "MKA",
      m4a: "M4A",
      unselected: "Not selected",
    },
    whatWillHappen: "What will happen",
    automaticPublication: "Automatic publication",
    automaticPublicationEnabled:
      "Enabled — first publication starts at or above the quality threshold",
    automaticPublicationDisabled: "Disabled",
    sourceFilesAfterPublication: "Source files after successful publication",
    remove: "Remove",
    keep: "Keep",
    tools: "Tools",
    ffmpeg: "FFmpeg",
    fpcalc: "fpcalc",
    metadataAndLyrics: "Metadata and lyrics",
    musicBrainz: "MusicBrainz",
    lrclibLyrics: "LRCLIB lyrics",
    acoustid: "AcoustID",
    lyricsEnabled: "Enabled — available for search",
    lyricsDisabled: "Disabled",
    verified: "Both keys verified",
    unverified: "Both keys saved, unverified",
    incomplete: "One key missing",
    missing: "Keys not set (optional)",
    genres: "Genre catalog",
    technicalDetails: "Technical details",
    platform: "Platform",
    toolsDirectory: "Tools directory",
    lastMusicBrainzCheck: "Last MusicBrainz check",
    lastFfmpegCheck: "Last FFmpeg check",
    lastFpcalcCheck: "Last fpcalc check",
    nextStep:
      "Next: add a music source and start a scan. Import does not start automatically.",
  },
  ru: {
    readyTitle: "Готово к работе",
    needsAttention: "Требует внимания",
    notReadyIntro: "Настройка пока не готова:",
    serverNotReady: "Сервер сообщил, что конфигурация не готова.",
    publication: "Публикация",
    serverDirectory: "Каталог на сервере",
    format: "Формат публикации",
    formats: {
      source: "Исходный формат",
      mka: "MKA",
      m4a: "M4A",
      unselected: "Не выбран",
    },
    whatWillHappen: "Что будет происходить",
    automaticPublication: "Автопубликация",
    automaticPublicationEnabled:
      "Включена — первая публикация запускается при оценке не ниже порога",
    automaticPublicationDisabled: "Выключена",
    sourceFilesAfterPublication: "Исходники после успешной публикации",
    remove: "Удалять",
    keep: "Сохранять",
    tools: "Инструменты",
    ffmpeg: "FFmpeg",
    fpcalc: "fpcalc",
    metadataAndLyrics: "Метаданные и тексты",
    musicBrainz: "MusicBrainz",
    lrclibLyrics: "Тексты LRCLIB",
    acoustid: "AcoustID",
    lyricsEnabled: "Включены — доступны для поиска",
    lyricsDisabled: "Выключены",
    verified: "Оба ключа проверены",
    unverified: "Оба ключа сохранены без проверки",
    incomplete: "Не хватает одного ключа",
    missing: "Ключи не заданы (необязательно)",
    genres: "Каталог жанров",
    technicalDetails: "Технические сведения",
    platform: "Платформа",
    toolsDirectory: "Каталог инструментов",
    lastMusicBrainzCheck: "Последняя проверка MusicBrainz",
    lastFfmpegCheck: "Последняя проверка FFmpeg",
    lastFpcalcCheck: "Последняя проверка fpcalc",
    nextStep:
      "Следующий шаг: добавьте источник музыки и запустите сканирование. Импорт не запускается автоматически.",
  },
} as const;

const sectionClassName =
  "grid min-w-0 gap-3 rounded-xl border border-[var(--line)] bg-[var(--surface)] p-5";
const headingClassName = "m-0 text-sm font-semibold text-[var(--ink)]";
const listClassName = "m-0 grid gap-2";
const rowClassName = "grid min-w-0 gap-0.5";
const labelClassName = "text-xs font-semibold text-[var(--muted)]";
const valueClassName = "m-0 wrap-anywhere";

function SummaryRow({ label, value }: { label: string; value: string }) {
  return (
    <div className={rowClassName}>
      <dt className={labelClassName}>{label}</dt>
      <dd className={valueClassName}>{value}</dd>
    </div>
  );
}

function formatCheckTime(value: string, locale: SetupSummaryLocale) {
  const date = new Date(value);
  return Number.isNaN(date.getTime())
    ? value
    : date.toLocaleString(locale, { dateStyle: "medium", timeStyle: "short" });
}

function formatToolStatus(
  tool: SetupSummaryTool,
  copy: (typeof setupMessages)[SetupSummaryLocale],
) {
  switch (tool.state) {
    case "ready":
      return `${copy.ready}${tool.version}`;
    case "notReady":
      return `${copy.toolNotReady}${tool.installationState})`;
    case "loading":
      return copy.loading;
    case "unknown":
      return copy.unknownToolState;
  }
}

export function SetupSummaryView({
  locale,
  status,
  values,
}: SetupSummaryViewProps) {
  const copy = copyByLocale[locale];
  const setupCopy = setupMessages[locale];
  const baseId = useId();
  const publicationId = `${baseId}-publication`;
  const toolsId = `${baseId}-tools`;
  const metadataId = `${baseId}-metadata`;
  const { publication, tools, metadata, technical } = values;
  const selectedFormat = publication.format;
  const format =
    selectedFormat === "source" ||
    selectedFormat === "mka" ||
    selectedFormat === "m4a"
      ? selectedFormat
      : "unselected";
  const explanation =
    format === "source"
      ? setupCopy.sourceFormatExplanation
      : format === "mka"
        ? setupCopy.mkaExplanation
        : format === "m4a"
          ? setupCopy.m4aExplanation
          : "";
  return (
    <div className="grid min-w-0 gap-3 text-sm text-[var(--ink)]">
      <h3 className="m-0 text-base font-semibold">
        {status.healthy ? copy.readyTitle : copy.needsAttention}
      </h3>
      {!status.healthy && (
        <div
          role="alert"
          className="grid gap-1 rounded-lg border border-[color-mix(in_srgb,var(--error)_25%,transparent)] bg-[var(--error-soft)] px-3.5 py-2.5 text-sm text-[var(--error)]"
        >
          <p className="m-0">{copy.notReadyIntro}</p>
          {status.problems.length ? (
            <ul className="m-0 grid list-disc gap-1 pl-5">
              {status.problems.map((problem) => (
                <li key={problem}>{problem}</li>
              ))}
            </ul>
          ) : (
            <p className="m-0">{copy.serverNotReady}</p>
          )}
        </div>
      )}
      <section aria-labelledby={publicationId} className={sectionClassName}>
        <h4 id={publicationId} className={headingClassName}>
          {copy.publication}
        </h4>
        <dl className={listClassName}>
          <SummaryRow
            label={copy.serverDirectory}
            value={publication.directory || setupCopy.notSpecified}
          />
          <SummaryRow label={copy.format} value={copy.formats[format]} />
          <SummaryRow label={copy.whatWillHappen} value={explanation} />
          {publication.removeSources !== undefined && (
            <SummaryRow
              label={copy.sourceFilesAfterPublication}
              value={publication.removeSources ? copy.remove : copy.keep}
            />
          )}
          {publication.autoCompleteAlbums !== undefined && (
            <SummaryRow
              label={copy.automaticPublication}
              value={
                publication.autoCompleteAlbums
                  ? copy.automaticPublicationEnabled
                  : copy.automaticPublicationDisabled
              }
            />
          )}
        </dl>
      </section>
      {tools && (
        <section aria-labelledby={toolsId} className={sectionClassName}>
          <h4 id={toolsId} className={headingClassName}>
            {copy.tools}
          </h4>
          {tools.notice && (
            <p role="status" className="m-0">
              {tools.notice}
            </p>
          )}
          <dl className={listClassName}>
            <SummaryRow
              label={copy.ffmpeg}
              value={formatToolStatus(tools.ffmpeg, setupCopy)}
            />
            <SummaryRow
              label={copy.fpcalc}
              value={formatToolStatus(tools.fpcalc, setupCopy)}
            />
          </dl>
        </section>
      )}
      {metadata && (
        <section aria-labelledby={metadataId} className={sectionClassName}>
          <h4 id={metadataId} className={headingClassName}>
            {copy.metadataAndLyrics}
          </h4>
          <dl className={listClassName}>
            <SummaryRow
              label={copy.musicBrainz}
              value={
                metadata.musicbrainz.verified
                  ? `${setupCopy.connectionChecked}${metadata.musicbrainz.endpoint ?? setupCopy.publicService}`
                  : setupCopy.connectionNotChecked
              }
            />
            {metadata.lrclibEnabled !== undefined && (
              <SummaryRow
                label={copy.lrclibLyrics}
                value={
                  metadata.lrclibEnabled
                    ? copy.lyricsEnabled
                    : copy.lyricsDisabled
                }
              />
            )}
            {metadata.acoustID !== undefined && (
              <SummaryRow
                label={copy.acoustid}
                value={copy[metadata.acoustID]}
              />
            )}
            {metadata.genreCatalogReady !== undefined && (
              <SummaryRow
                label={copy.genres}
                value={
                  metadata.genreCatalogReady
                    ? setupCopy.genreCatalogLoaded
                    : setupCopy.genreCatalogMissing
                }
              />
            )}
          </dl>
        </section>
      )}
      {technical && (
        <details className={sectionClassName}>
          <summary className="cursor-pointer font-semibold">
            {copy.technicalDetails}
          </summary>
          <dl className={`${listClassName} mt-2`}>
            <SummaryRow
              label={copy.platform}
              value={technical.platform ?? setupCopy.noData}
            />
            <SummaryRow
              label={copy.toolsDirectory}
              value={technical.toolsDirectory || setupCopy.notSpecified}
            />
            <SummaryRow
              label={copy.lastMusicBrainzCheck}
              value={formatCheckTime(
                technical.musicbrainzCheckedAt || setupCopy.noData,
                locale,
              )}
            />
            <SummaryRow
              label={copy.lastFfmpegCheck}
              value={formatCheckTime(
                technical.ffmpegCheckedAt || setupCopy.noData,
                locale,
              )}
            />
            <SummaryRow
              label={copy.lastFpcalcCheck}
              value={formatCheckTime(
                technical.fpcalcCheckedAt || setupCopy.noData,
                locale,
              )}
            />
          </dl>
        </details>
      )}
      {values.showNextStep && <p className="m-0">{copy.nextStep}</p>}
    </div>
  );
}
