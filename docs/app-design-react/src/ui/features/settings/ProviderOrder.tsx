import { AppButton } from "../../components/AppButton";
import { AppSwitch } from "../../components/AppSwitch";
import { EditionCard, type EditionInfo } from "../../components/EditionCard";
import { useReorder } from "../../components/useReorder";
import type { Locale } from "../../i18n/types";
import { libraryReleaseHref } from "../library/libraryDetailRoute";
import { settingsMessages } from "./settingsFormMessages";
import { settingsTabHash } from "./settingsRoute";

export type ProviderCategory = "catalogs" | "lyrics" | "covers" | "portraits";
export type LyricsMode = "any" | "synced" | "plain";
export type PriorityRow = {
  id: string;
  current?: EditionInfo;
  proposed?: EditionInfo;
  coverage?: { covered: number; total: number };
  reason:
    | "fixed"
    | "partial"
    | "same"
    | "change"
    | "unavailable"
    | "review"
    | "pairProjection";
  pinned: number;
};
type Candidate = { name: string; album: number; accepted: number };
export type ProviderOrderModel = {
  busy?: boolean;
  error?:
    | "load"
    | "save"
    | "unconfirmed"
    | "changed"
    | "preview"
    | "busy"
    | "unknown"
    | "conflict";
  retry?: () => void;
  example?: {
    threshold: number;
    candidates: Candidate[];
    selected?: Candidate;
    total: number;
  };
  groups: {
    category: ProviderCategory;
    providers: {
      name: string;
      enabled: boolean;
      dirty?: boolean;
      toggle: (enabled: boolean) => void;
      move: (target: number) => void;
    }[];
  }[];
  lyricsMode?: LyricsMode;
  setLyricsMode?: (value: LyricsMode) => void;
  library?: {
    preview?: { rows: PriorityRow[]; stale: boolean };
    applied?: number;
    calculate: () => void;
    apply: () => void;
    cancel: () => void;
  };
};

const help = "text-xs text-[var(--muted)]";
function ProviderList({
  locale,
  providers,
  busy,
}: {
  locale: Locale;
  providers: ProviderOrderModel["groups"][number]["providers"];
  busy: boolean;
}) {
  const order = useReorder(
    locale,
    providers.map((p) => p.name),
    (from, to) => providers[from].move(to),
    busy,
  );
  return (
    <ol className="m-0 list-none divide-y divide-[var(--line)] p-0">
      {providers.map((provider, index) => (
        <li
          key={provider.name}
          {...order.item(index)}
          className="flex flex-wrap items-center gap-2 py-1"
        >
          {order.handle(index, provider.name)}
          <AppSwitch
            label={
              locale === "ru"
                ? provider.name + " включён"
                : provider.name + " is enabled"
            }
            isSelected={provider.enabled}
            isDisabled={busy}
            description={
              provider.dirty
                ? locale === "ru"
                  ? `Есть несохранённые изменения ${provider.name}.`
                  : `${provider.name} has unsaved changes.`
                : undefined
            }
            onChange={provider.toggle}
          />
        </li>
      ))}
    </ol>
  );
}

export function ProviderOrder({
  locale,
  model,
}: {
  locale: Locale;
  model: ProviderOrderModel;
}) {
  const ru = locale === "ru";
  const labels = ru
    ? {
        catalogs: "Каталоги",
        lyrics: "Тексты",
        covers: "Обложки",
        portraits: "Фото исполнителей",
      }
    : {
        catalogs: "Catalogues",
        lyrics: "Lyrics",
        covers: "Cover art",
        portraits: "Artist photos",
      };
  const reasons = ru
    ? {
        fixed: "Издание останется без изменений",
        review: "Нужен ручной разбор",
        partial: "Новое издание не покрывает все опубликованные позиции",
        pairProjection:
          "Источник сохранён. Для другой пары нельзя проверить теги, путь и текст.",
        same: "Источник уже выбран",
        change: "Сменится источник",
        unavailable: "Нет доступных изданий",
      }
    : {
        fixed: "Edition will stay unchanged",
        review: "Manual review required",
        partial: "The new edition lacks published positions",
        pairProjection:
          "Source retained. Tags, path and lyrics cannot be verified for a different pair.",
        same: "Source already selected",
        change: "Source will change",
        unavailable: "No available editions",
      };
  const errors = ru
    ? {
        load: "Не удалось загрузить порядок поиска.",
        save: "Не удалось сохранить порядок поиска.",
        unconfirmed:
          "Сохранение не подтверждено. Проверьте перечитанные настройки каталогов.",
        changed:
          "Настройки каталогов изменились. Проверьте текущий порядок и повторите действие.",
        preview: "Не удалось рассчитать предпросмотр. Повторите расчёт.",
        busy: "Сервис временно занят. Попробуйте применить изменения ещё раз.",
        unknown:
          "Неизвестно, применены ли изменения. Повторите подтверждение. Закрытие предпросмотра не отменит уже внесённые изменения.",
        conflict: "Данные изменились. Обновите страницу или предпросмотр.",
      }
    : {
        load: "Could not load the search order.",
        save: "Could not save the search order.",
        unconfirmed: "Save not confirmed. Check the reloaded catalog settings.",
        changed:
          "Catalog settings changed. Check the current order and try again.",
        preview: "Could not calculate the preview. Try again.",
        busy: "The service is temporarily busy. Try applying the changes again.",
        unknown:
          "It’s unclear whether the changes were applied. Retry confirmation. Closing the preview won’t undo changes already made.",
        conflict: "Data changed. Reload the page or refresh the preview.",
      };
  const { library, example, busy = false, error, retry, setLyricsMode } = model;
  const unknown = error === "unknown";
  const percent = new Intl.NumberFormat(locale, {
    style: "percent",
    maximumFractionDigits: 2,
  });
  const preview = library?.preview;
  const stale = preview?.stale || error === "conflict";
  const changes = preview?.rows.filter((row) => row.reason === "change").length;
  return (
    <section className="grid min-w-0 gap-4 border-t border-[var(--line)] pt-4">
      <h3 className="font-semibold">
        {ru ? "Порядок поиска" : "Search order"}
      </h3>
      <p className={help}>
        {ru
          ? "Перетащите провайдера за рукоятку или выберите номер. Первым используется подходящий включённый провайдер с наименьшим номером. Отключение останавливает запросы и фоновые обновления. Данные и связи сохраняются."
          : "Drag a provider by its grip or choose a position. The first eligible enabled provider takes priority. Disabling stops requests and background updates. Saved data and links remain available."}
      </p>
      {error && (
        <div className="grid justify-items-start gap-2">
          <p role="alert" className="text-[var(--error)]">
            {errors[error]}
          </p>
          {error === "load" && retry && (
            <AppButton isDisabled={busy} onPress={retry}>
              {ru ? "Повторить загрузку" : "Retry loading"}
            </AppButton>
          )}
        </div>
      )}
      <div className="grid gap-3 lg:grid-cols-2">
        {model.groups.map(({ category, providers }) => (
          <section
            key={category}
            aria-label={labels[category]}
            className="min-w-0 rounded-lg border border-[var(--line)] p-3"
          >
            <h4 className="mb-2 font-semibold">{labels[category]}</h4>
            <ProviderList locale={locale} providers={providers} busy={busy} />
            {category === "lyrics" && providers.length === 1 && (
              <p className={help}>{settingsMessages[locale].lrclibHelp}</p>
            )}
            {!providers.some((p) => p.enabled) && (
              <p className={help}>
                {ru ? "Поиск отключён" : "Search disabled"}
              </p>
            )}
            {category === "lyrics" && model.lyricsMode && setLyricsMode && (
              <label className="mt-2 grid gap-1">
                {ru ? "Тип текста" : "Lyrics type"}
                <select
                  className="min-h-9 w-full rounded-lg border border-[var(--control)] bg-[var(--surface)] px-2"
                  value={model.lyricsMode}
                  disabled={busy}
                  onChange={(event) =>
                    setLyricsMode(event.target.value as LyricsMode)
                  }
                >
                  <option value="any">
                    {ru
                      ? "Сначала синхронизированный у всех"
                      : "Synced across all providers first"}
                  </option>
                  <option value="synced">
                    {ru ? "Только синхронизированный" : "Synced only"}
                  </option>
                  <option value="plain">
                    {ru ? "Только обычный" : "Plain only"}
                  </option>
                </select>
              </label>
            )}
          </section>
        ))}
      </div>
      {example && (
        <details className="rounded-lg border border-[var(--line)] p-3">
          <summary className="cursor-pointer font-medium">
            {ru ? "Расчёт для новой группы" : "New group calculation"} ·{" "}
            {ru ? "порог" : "threshold"} {percent.format(example.threshold)}
          </summary>
          <p className="my-2">
            {ru
              ? "Сравниваем с порогом сначала альбом, затем каждую пару. Используем первый подходящий каталог. Остальные связи сохраняем без дополнения альбома."
              : "Check the album first, then each pair. Use the first eligible catalogue and keep other links without filling gaps from them."}
          </p>
          {example.candidates.map((item) => (
            <p key={item.name} className="py-1">
              {item.name} · {ru ? "альбом" : "album"}{" "}
              {percent.format(item.album)} ·{" "}
              {item.album < example.threshold
                ? ru
                  ? "ниже порога"
                  : "below threshold"
                : `${item.accepted} / ${example.total}`}
            </p>
          ))}
          <p className="my-2 font-medium" role="status">
            {example.selected && `${example.selected.name} · `}
            {ru ? "На ручной разбор" : "For manual review"} ·{" "}
            {example.total - (example.selected?.accepted ?? 0)}
          </p>
          <a
            className="text-[var(--accent-strong)] underline"
            href={settingsTabHash("general")}
          >
            {ru
              ? "Изменить порог в общих настройках"
              : "Edit threshold in General"}
          </a>
        </details>
      )}
      {library && (
        <>
          <div className="grid gap-1">
            <h3 className="font-semibold">
              {ru
                ? "Приоритеты каталогов в медиатеке"
                : "Catalogue priorities in the library"}
            </h3>
            <p className={help}>
              {ru
                ? "Для опубликованных альбомов нужен отдельный просмотр и подтверждение. Ручные правки и закреплённые издания сохранятся."
                : "Review and confirm separately for published albums. Manual edits and pinned editions are preserved."}
            </p>
          </div>
          {preview && (
            <div className="grid gap-2">
              {preview.rows.map((row) => (
                <div
                  key={row.id}
                  className="grid min-w-0 gap-2 rounded-lg border border-[var(--line)] p-3"
                >
                  <div className="flex flex-wrap items-baseline justify-between gap-2">
                    <strong>{reasons[row.reason]}</strong>
                    <a
                      className="text-sm text-[var(--accent-strong)] underline"
                      href={libraryReleaseHref(row.id)}
                    >
                      {ru ? "Открыть альбом" : "Open album"}
                    </a>
                  </div>
                  <div className="grid gap-3 md:grid-cols-2">
                    <div className="min-w-0">
                      <p className={help}>
                        {ru ? "Текущее издание" : "Current edition"}
                      </p>
                      {row.current ? (
                        <EditionCard edition={row.current} locale={locale} />
                      ) : (
                        <p>
                          {ru ? "Нет текущего издания" : "No current edition"}
                        </p>
                      )}
                    </div>
                    {row.proposed && (
                      <div className="min-w-0">
                        <p className={help}>
                          {ru ? "Предлагаемое издание" : "Proposed edition"}
                        </p>
                        <EditionCard edition={row.proposed} locale={locale} />
                        {row.coverage && (
                          <p className="mt-1 text-sm font-medium">
                            {ru
                              ? `Покрыто ${row.coverage.covered} из ${row.coverage.total} опубликованных позиций`
                              : `Covers ${row.coverage.covered} of ${row.coverage.total} published positions`}
                          </p>
                        )}
                      </div>
                    )}
                  </div>
                  <div className={help}>
                    {row.pinned > 0 && (
                      <p>
                        {ru ? "Закреплено треков" : "Pinned tracks"} ·{" "}
                        {row.pinned}
                      </p>
                    )}
                  </div>
                </div>
              ))}
              {preview.stale && error !== "conflict" && (
                <p role="alert" className="text-[var(--error)]">
                  {ru
                    ? "Данные изменились. Обновите предпросмотр."
                    : "Data changed. Refresh the preview."}
                </p>
              )}
            </div>
          )}
          <div className="flex flex-wrap gap-2">
            {(!preview || stale || error === "preview") && (
              <AppButton
                className="whitespace-normal"
                isDisabled={busy}
                onPress={library.calculate}
              >
                {preview
                  ? ru
                    ? "Обновить предпросмотр"
                    : "Refresh preview"
                  : ru
                    ? "Предпросмотр для медиатеки"
                    : "Preview library changes"}
              </AppButton>
            )}
            {preview && (
              <>
                <AppButton
                  variant="primary"
                  isDisabled={busy || stale || !changes || error === "preview"}
                  onPress={library.apply}
                >
                  {unknown
                    ? ru
                      ? "Повторить подтверждение"
                      : "Retry confirmation"
                    : `${ru ? "Применить" : "Apply"} · ${changes}`}
                </AppButton>
                <AppButton isDisabled={busy} onPress={library.cancel}>
                  {unknown
                    ? ru
                      ? "Закрыть предпросмотр"
                      : "Close preview"
                    : ru
                      ? "Отмена"
                      : "Cancel"}
                </AppButton>
              </>
            )}
          </div>
          {library.applied !== undefined && (
            <p role="status">
              {ru ? "Изменено альбомов" : "Albums changed"} · {library.applied}
            </p>
          )}
        </>
      )}
    </section>
  );
}
