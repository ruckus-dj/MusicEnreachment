import { useId, useRef, useState } from "react";
import type { Locale } from "../../i18n/types";
import {
  libraryPositionHref,
  libraryReleaseHref,
} from "../library/libraryDetailRoute";
import type { AutomaticPublicationIssue } from "./pipelineSnapshot";

const copy = {
  en: {
    title: "Automatic publication: attention needed",
    blocked: "Publication did not start.",
    review: "Review publication",
    primaryArtist: "Choose the primary artist, then start publication.",
    source: "Choose an audio source, then start publication.",
    lyrics: "Review lyrics, then start publication.",
    interrupted: "Preparation was interrupted. Open the track to try again.",
    cover:
      "The edition cover could not be loaded. Publication can use a fallback or proceed without a cover.",
    openRelease: "Open release",
    retryCover: "Retry cover download",
    retryBusy: "Requesting…",
    retryQueued: "Cover download requested.",
    retryFailed: "Could not request the cover download. Try again.",
  },
  ru: {
    title: "Автопубликация: требуется внимание",
    blocked: "Публикация не запустилась.",
    review: "Проверить публикацию",
    primaryArtist: "Выберите основного артиста, затем запустите публикацию.",
    source: "Выберите источник аудио, затем запустите публикацию.",
    lyrics: "Проверьте текст, затем запустите публикацию.",
    interrupted:
      "Подготовка прервалась. Откройте трек, чтобы повторить публикацию.",
    cover:
      "Не удалось загрузить обложку издания. Публикация может использовать запасную обложку или продолжиться без неё.",
    openRelease: "Открыть релиз",
    retryCover: "Повторить загрузку обложки",
    retryBusy: "Отправляем запрос…",
    retryQueued: "Запрошена загрузка обложки.",
    retryFailed: "Не удалось запросить загрузку обложки. Попробуйте ещё раз.",
  },
} as const;

const actionClass =
  "font-medium text-[var(--accent)] underline underline-offset-2";

function messageFor(issue: AutomaticPublicationIssue, locale: Locale) {
  const text = copy[locale];
  if (issue.kind === "cover") return text.cover;
  switch (issue.reason) {
    case "primary_artist_required":
      return text.primaryArtist;
    case "automatic_album_manual_source_required":
      return text.source;
    case "automatic_album_manual_lyrics_required":
      return text.lyrics;
    case "automatic_publication_delivery_interrupted":
      return text.interrupted;
    default:
      return text.blocked;
  }
}

function CoverRetry({
  locale,
  retry,
}: {
  locale: Locale;
  retry: () => Promise<boolean>;
}) {
  const [state, setState] = useState<"idle" | "busy" | "queued" | "failed">(
    "idle",
  );
  const pending = useRef(false);
  const text = copy[locale];
  async function submit() {
    if (pending.current) return;
    pending.current = true;
    setState("busy");
    try {
      setState((await retry()) ? "queued" : "failed");
    } catch {
      setState("failed");
    } finally {
      pending.current = false;
    }
  }
  return (
    <span className="grid gap-1">
      <button
        type="button"
        className={`${actionClass} w-fit cursor-pointer text-left disabled:cursor-wait disabled:opacity-70`}
        disabled={state === "busy"}
        onClick={() => void submit()}
      >
        {state === "busy" ? text.retryBusy : text.retryCover}
      </button>
      {state === "queued" && <span role="status">{text.retryQueued}</span>}
      {state === "failed" && (
        <span role="alert" className="text-[var(--error)]">
          {text.retryFailed}
        </span>
      )}
    </span>
  );
}

export function AutomaticPublicationIssues({
  locale,
  issues,
}: {
  locale: Locale;
  issues: readonly AutomaticPublicationIssue[];
}) {
  const headingId = useId();
  if (issues.length === 0) return null;
  const text = copy[locale];
  return (
    <section
      aria-labelledby={headingId}
      className="min-w-0 border-t border-[var(--line)] px-4 py-3"
    >
      <h3
        id={headingId}
        className="m-0 text-sm font-semibold text-[var(--ink)]"
      >
        {text.title}
      </h3>
      <ul className="mt-1 mb-0 grid list-none gap-0 p-0 text-sm">
        {issues.map((issue) => {
          const releaseTarget =
            issue.kind === "cover" ||
            issue.reason === "primary_artist_required";
          const href = releaseTarget
            ? libraryReleaseHref(issue.releaseId)
            : libraryPositionHref(issue.releaseId, issue.positionId);
          return (
            <li
              key={issue.id}
              className="grid gap-1 border-b border-[var(--line)] py-2 last:border-b-0 sm:flex sm:items-baseline sm:justify-between sm:gap-4"
            >
              <span className="min-w-0 wrap-anywhere">
                {issue.label && (
                  <strong className="block font-medium">{issue.label}</strong>
                )}
                <span className="text-[var(--muted)]">
                  {messageFor(issue, locale)}
                </span>
              </span>
              <span className="grid shrink-0 gap-1">
                {issue.retryCover && (
                  <CoverRetry locale={locale} retry={issue.retryCover} />
                )}
                <a href={href} className={actionClass}>
                  {releaseTarget ? text.openRelease : text.review}
                </a>
              </span>
            </li>
          );
        })}
      </ul>
    </section>
  );
}
