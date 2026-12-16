import type { MatchingWorkspaceLocale } from "./types";

type AutomaticStage = {
  stage: string;
  query?: string;
  count?: number;
  reason?: string;
};

export type MatchingAutomaticHistory = {
  revision: string;
  status: string;
  stages: readonly AutomaticStage[];
};

const stages = [
  "artist",
  "catalog",
  "releases",
  "album",
  "track",
  "layout",
  "apply",
] as const;

const messages = {
  en: {
    heading: "Automatic matching history",
    query: "Query",
    count: "Results",
    reason: "Reason",
    noDetails: "No details recorded",
    unknownReason: "Unknown reason",
    artistNotFound: "MusicBrainz did not find the artist",
    artistNotFit: "MusicBrainz did not find a suitable artist",
    stages: {
      artist: "Artist",
      catalog: "Catalog",
      releases: "Releases",
      album: "Album",
      track: "Track",
      layout: "Layout",
      apply: "Apply match",
    },
    statuses: {
      not_started: "Search was not run",
      unknown: "Result not recorded",
      running: "In progress",
      no_results: "No results",
      no_layout: "No suitable layout",
      ambiguous: "Ambiguous match",
      provider_unavailable: "Provider unavailable",
      failed: "Automatic matching failed",
      review: "Needs review",
      unique: "One match found",
      applied: "Match applied",
      apply_conflict: "Conflict while applying match",
    },
    reasons: {
      artist_not_fit: "The artist did not match",
      artist_search_no_results: "The artist search returned no results",
      catalog_no_results: "The catalog had no results",
      no_candidates: "No candidates remained",
      no_layout: "No suitable layout",
      ambiguous: "More than one match fit",
      provider_unavailable: "Provider unavailable",
      failed: "The stage failed",
      apply_conflict: "A conflict prevented the match from being applied",
      unique: "One match fit",
      applied: "Match applied",
    },
  },
  ru: {
    heading: "История автоматического сопоставления",
    query: "Запрос",
    count: "Результаты",
    reason: "Причина",
    noDetails: "Подробности не записаны",
    unknownReason: "Неизвестная причина",
    artistNotFound: "MusicBrainz не нашёл исполнителя",
    artistNotFit: "MusicBrainz не нашёл подходящего исполнителя",
    stages: {
      artist: "Исполнитель",
      catalog: "Каталог",
      releases: "Релизы",
      album: "Альбом",
      track: "Трек",
      layout: "Раскладка",
      apply: "Применение",
    },
    statuses: {
      not_started: "Поиск не запускался",
      unknown: "Результат не записан",
      running: "В процессе",
      no_results: "Нет результатов",
      no_layout: "Нет подходящей раскладки",
      ambiguous: "Неоднозначное совпадение",
      provider_unavailable: "Провайдер недоступен",
      failed: "Сбой автоматического сопоставления",
      review: "Нужна проверка",
      unique: "Найдено одно совпадение",
      applied: "Совпадение применено",
      apply_conflict: "Конфликт применения",
    },
    reasons: {
      artist_not_fit: "Исполнитель не подошёл",
      artist_search_no_results: "Поиск исполнителя не дал результатов",
      catalog_no_results: "В каталоге нет результатов",
      no_candidates: "Подходящих кандидатов не осталось",
      no_layout: "Нет подходящей раскладки",
      ambiguous: "Подошло несколько совпадений",
      provider_unavailable: "Провайдер недоступен",
      failed: "Этап завершился с ошибкой",
      apply_conflict: "Конфликт помешал применить совпадение",
      unique: "Подошло одно совпадение",
      applied: "Совпадение применено",
    },
  },
};

function labelFor(labels: Record<string, string>, code: string) {
  return Object.hasOwn(labels, code) ? labels[code] : undefined;
}

export function MatchingAutomaticHistoryView({
  history,
  locale,
}: {
  history: MatchingAutomaticHistory | null;
  locale: MatchingWorkspaceLocale;
}) {
  const copy = messages[locale];
  const genericStatus =
    (history && labelFor(copy.statuses, history.status)) ??
    copy.statuses.unknown;
  const entries = new Map<string, [number, AutomaticStage][]>();
  for (const [index, entry] of (history?.stages ?? []).entries()) {
    const records = entries.get(entry.stage) ?? [];
    records.push([index, entry]);
    entries.set(entry.stage, records);
  }
  const artistReason = entries.get("artist")?.at(-1)?.[1].reason;
  const status =
    history?.status === "no_results" &&
    artistReason === "artist_search_no_results"
      ? copy.artistNotFound
      : history?.status === "review" && artistReason === "artist_not_fit"
        ? copy.artistNotFit
        : genericStatus;
  const formatCount = new Intl.NumberFormat(locale);

  return (
    <details className="shrink-0 text-sm">
      <summary className="cursor-pointer rounded px-1 py-1 text-[var(--muted)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent)]">
        <span>{status}</span>
        <span className="ml-2 text-[var(--accent)] underline underline-offset-2">
          {locale === "ru" ? "Подробности" : "Details"}
        </span>
      </summary>
      <div className="max-h-[16dvh] space-y-2 overflow-y-auto border-t border-[var(--line)] px-1 py-2">
        <h3 className="font-medium">{copy.heading}</h3>
        {entries.size ? (
          <dl className="space-y-1">
            {stages.map((stage) => {
              const records = entries.get(stage);
              if (!records?.length) return null;
              return (
                <div
                  key={stage}
                  className="grid gap-x-3 gap-y-0.5 sm:grid-cols-[8rem_minmax(0,1fr)]"
                >
                  <dt className="font-medium">{copy.stages[stage]}</dt>
                  {records.map(([key, record]) => (
                    <dd
                      key={key}
                      className="flex flex-wrap gap-x-3 gap-y-0.5 sm:col-start-2"
                    >
                      {record.query ? (
                        <div>
                          {copy.query}:{" "}
                          <bdi className="[overflow-wrap:anywhere]">
                            {record.query}
                          </bdi>
                        </div>
                      ) : null}
                      {record.count != null ? (
                        <div>
                          {copy.count}: {formatCount.format(record.count)}
                        </div>
                      ) : null}
                      {record.reason ? (
                        <div>
                          {copy.reason}:{" "}
                          {labelFor(copy.reasons, record.reason) ??
                            copy.unknownReason}
                        </div>
                      ) : null}
                      {!record.query &&
                      record.count == null &&
                      !record.reason ? (
                        <span className="text-[var(--muted)]">
                          {copy.noDetails}
                        </span>
                      ) : null}
                    </dd>
                  ))}
                </div>
              );
            })}
          </dl>
        ) : (
          <p className="text-[var(--muted)]">{copy.noDetails}</p>
        )}
      </div>
    </details>
  );
}
