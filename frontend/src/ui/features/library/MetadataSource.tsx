import { useState } from "react";
import { Dialog, Modal, ModalOverlay } from "react-aria-components";
import { AppButton } from "../../components/AppButton";
import { AppSearchField } from "../../components/AppSearchField";
import { EditionCard, type EditionInfo } from "../../components/EditionCard";
import { StatusBadge } from "../../components/StatusBadge";
import { ui } from "../../components/uiStyles";
import type { Locale } from "../../i18n/types";
import { settingsTabHash } from "../settings/settingsRoute";
import { CommandReceipt, type ReceiptState } from "./CommandReceipt";

type Choice = {
  coverageGap?: boolean;
  current?: EditionInfo & { id: string };
  disabled: boolean;
  pinned?: string;
  choices: {
    id: string;
    edition: EditionInfo;
    covered: number;
    unavailable: boolean;
    saved: boolean;
  }[];
  busy?: boolean;
  choose: (value: string, onSaved?: () => void) => void;
};

type Track = Choice & { id: string; position: string; title: string };

export type MetadataSourceModel = { retry: () => void } | MetadataSourceData;

export type MetadataSourceData = {
  installation?:
    | { preview: () => void; dismiss?: never }
    | { dismiss: () => void; preview?: never };
  receipt?: ReceiptState;
  review?:
    | { status: "loading" }
    | { status: "error"; retry: () => void }
    | { status: "waiting" }
    | { status: "clear" };
  resume?: () => void;
  preview?: SourcePreview;
  feedback?: "saved" | "conflict" | "uncertain";
  album: Choice;
  tracks: Track[];
};

export type SourceKey = {
  provider: string;
  provider_release_id: string;
  provider_track_id: string;
};
type SourceState = {
  effective: SourceKey | null;
  saved: SourceKey | null;
  pinned: boolean;
};
export type SourceChange = {
  position_id: string;
  before: SourceState;
  after: SourceState;
};

function sameSource({ before, after }: SourceChange) {
  const a = before.effective;
  const b = after.effective;
  return (
    a?.provider === b?.provider &&
    a?.provider_release_id === b?.provider_release_id &&
    a?.provider_track_id === b?.provider_track_id
  );
}

export type SourcePreview = {
  token: string;
  active_review: boolean;
  hidden_album_changes: (SourceChange & {
    label: string;
    from: string | null;
    to: string | null;
  })[];
  installation?: boolean;
  prepareLyrics?: () => void;
  fullReplacement?: { accepted: boolean; change: (accepted: boolean) => void };
  target: EditionInfo;
  scope?: string;
  pin: boolean;
  stale: boolean;
  confirmationBusy?: boolean;
  blocked: boolean;
  changedTarget?: boolean;
  rows: {
    id: string;
    label: string;
    from: string;
    to: string;
    change: SourceChange;
    originUnknown?: boolean;
    pair?: {
      before: string | null;
      after: string | null;
      recordingBound: boolean;
    };
    incomplete?: boolean;
    lyrics?: {
      state:
        | "disabled"
        | "needsPreparation"
        | "preparing"
        | "found"
        | "absent"
        | "instrumental"
        | "failed";
      effect: "pending" | "keep" | "replace" | "remove" | "none";
      retryable?: boolean;
    };
    tags: {
      name: string;
      before: string[] | null;
      after: string[] | null;
      removed?: boolean;
    }[];
    path?: { before: string; after: string };
    reason?:
      | "protected"
      | "missing"
      | "occupied"
      | "unpublished"
      | "pinned"
      | "pairProjection";
  }[];
  cancel: () => void;
  close: () => void;
  refresh: () => void;
  confirm: () => void;
};

function LyricsSummary({
  lyrics,
  locale,
}: {
  lyrics: NonNullable<SourcePreview["rows"][number]["lyrics"]>;
  locale: Locale;
}) {
  const ru = locale === "ru";
  const states = ru
    ? {
        needsPreparation: "Для новых данных нужен результат поиска текста",
        preparing: "Подготавливаем текст…",
        found: "Текст найден",
        absent: "Отсутствие текста подтверждено",
        instrumental: "Инструментальная запись",
        disabled: "Все провайдеры текстов отключены. Поиск не выполняется",
        failed: "Не удалось получить текст. Его отсутствие не подтверждено",
      }
    : {
        needsPreparation: "The new metadata needs a lyrics lookup",
        preparing: "Preparing lyrics…",
        found: "Lyrics found",
        absent: "Confirmed that no lyrics are available",
        instrumental: "Instrumental recording",
        disabled: "All lyrics providers are disabled. No lookup will run",
        failed: "Lyrics lookup failed. Absence was not confirmed",
      };
  const effects = ru
    ? {
        pending: "Результат ещё не известен",
        keep:
          lyrics.state === "failed" || lyrics.state === "disabled"
            ? "Сохраним текущий текст и его исходный ключ"
            : "Текст не изменится",
        replace: "Запишем найденный текст",
        remove:
          lyrics.state === "failed"
            ? "Текущий текст не подходит для выбранного режима и будет удалён"
            : "Удалим прежний автоматический текст",
        none: "Файл останется без текста",
      }
    : {
        pending: "Result pending",
        keep:
          lyrics.state === "failed" || lyrics.state === "disabled"
            ? "Keep current lyrics and their original key"
            : "Lyrics unchanged",
        replace: "Write the retrieved lyrics",
        remove:
          lyrics.state === "failed"
            ? "Current lyrics are incompatible with this mode and will be removed"
            : "Remove the previous automatic lyrics",
        none: "The file will have no lyrics",
      };
  return (
    <p role={lyrics.state === "failed" ? "alert" : "status"}>
      {states[lyrics.state]} · {effects[lyrics.effect]}
      {lyrics.state === "failed" &&
        !lyrics.retryable &&
        (ru
          ? " · Повтор недоступен без названия, исполнителя или измеренной длительности."
          : " · Retrying requires a title, artist and available duration.")}
    </p>
  );
}

function SourceDialog({
  plan,
  locale,
}: {
  plan: SourcePreview;
  locale: Locale;
}) {
  const ru = locale === "ru";
  const title = plan.installation
    ? ru
      ? "Установка сохранённого выбора"
      : "Install saved selection"
    : plan.pin
      ? ru
        ? "Закрепить источник"
        : "Pin metadata source"
      : ru
        ? "Снять фиксацию"
        : "Remove pin";
  const reasons = ru
    ? {
        protected: "Файл изменён или недоступен",
        pairProjection:
          "Другая пара треков. Нельзя достоверно рассчитать теги, путь и текст. Смена источника заблокирована.",
        missing: "Нет позиции в издании",
        occupied: "Путь занят",
        unpublished: "Не опубликован",
        pinned: "Сохранится индивидуальная фиксация",
      }
    : {
        protected: "File changed or unavailable",
        pairProjection:
          "Different track pair. Tags, path and lyrics cannot be reliably projected. Source change blocked.",
        missing: "Missing edition position",
        occupied: "Path already in use",
        unpublished: "Unpublished",
        pinned: "Track pin retained",
      };
  const pendingLyrics = plan.rows.some(
    (row) => row.lyrics?.effect === "pending",
  );
  const preparing = plan.rows.some((row) => row.lyrics?.state === "preparing");
  const blocked =
    plan.blocked ||
    plan.rows.some(
      (row) =>
        row.incomplete ||
        (row.originUnknown && row.tags.length && !plan.fullReplacement),
    );
  const count = plan.rows.filter((row) => row.tags.length || row.path).length;
  const unchanged = ru ? "Без изменений файлов" : "No file changes";
  return (
    <ModalOverlay
      isOpen
      isDismissable
      onOpenChange={(open) => {
        if (!open) plan.close();
      }}
      className="fixed inset-0 z-50 grid place-items-center bg-black/50 p-3"
    >
      <Modal className="max-h-[88dvh] w-full max-w-2xl overflow-auto rounded-lg bg-[var(--surface)] p-5 text-[var(--ink)]">
        <Dialog
          aria-label={title}
          className="grid gap-3 wrap-anywhere outline-none"
        >
          <h3 className={ui.sectionTitle}>
            {title} · {plan.scope ?? (ru ? "Альбом" : "Album")}
          </h3>
          {!plan.pin && (
            <p>
              {plan.scope
                ? ru
                  ? "Наследовать источник альбома"
                  : "Inherit album source"
                : ru
                  ? "Автовыбор по приоритету"
                  : "Automatic by priority"}
              {" · "}
              {ru
                ? "Источник может остаться прежним. Снятие фиксации не отменяет предыдущие изменения."
                : "The source may stay the same. Removing a pin does not undo earlier changes."}
            </p>
          )}
          <EditionCard edition={plan.target} locale={locale} />
          <p>
            {ru
              ? "Позиций со сменой действующей пары"
              : "Positions with a different effective pair"}{" "}
            · {plan.rows.filter((row) => !sameSource(row.change)).length}
          </p>
          {plan.active_review && (
            <p role="status">
              {ru
                ? "Выбор можно сохранить. Установка будет ждать разбора сопоставления альбома."
                : "You can save the selection. Installation will wait for album matching review."}
            </p>
          )}
          {!!plan.hidden_album_changes.length && (
            <section>
              <h4>
                {ru
                  ? "Наследование под фиксациями треков"
                  : "Inheritance under track pins"}
              </h4>
              <p>
                {ru
                  ? "Фиксации сохранятся. Изменится источник, который треки унаследуют при снятии фиксаций."
                  : "Pins stay in place. These sources will be inherited if the pins are removed."}
              </p>
              {plan.hidden_album_changes.map((row) => (
                <p key={row.position_id}>
                  {row.label} · {row.from ?? "—"} → {row.to ?? "—"}
                </p>
              ))}
            </section>
          )}
          <p className={ui.fieldHelp}>
            {ru
              ? "Ручные правки, связи и аудио сохранятся."
              : "Manual edits, matches and audio will be preserved."}
          </p>
          {plan.rows.map((row) => (
            <div
              key={row.id}
              className="grid gap-1 border-t border-[var(--line)] pt-2 text-sm"
            >
              <strong>
                {row.label} · {row.from} → {row.to}
              </strong>
              {row.reason && <span>{reasons[row.reason]}</span>}
              {row.pair && (
                <span>
                  {ru ? "Пара источника" : "Source pair"} ·{" "}
                  {row.pair.before ?? "∅"} → {row.pair.after ?? "∅"}
                  {!row.pair.recordingBound &&
                    (ru
                      ? " · Связь с записью не подтверждена"
                      : " · Recording binding not confirmed")}
                </span>
              )}
              {row.lyrics && (
                <LyricsSummary lyrics={row.lyrics} locale={locale} />
              )}
              {row.incomplete ? (
                <p role="alert">
                  {ru
                    ? "Источник тегов неизвестен. Список изменений неполный или сохранность пользовательских полей не подтверждена. Полная замена заблокирована."
                    : "Tag origin unknown. The diff is incomplete or user fields cannot be safely preserved. Full replacement is blocked."}
                </p>
              ) : (
                row.originUnknown && (
                  <span>
                    {ru
                      ? "Источник текущих тегов неизвестен"
                      : "Current tag origin unknown"}
                  </span>
                )
              )}
              {row.tags.map((tag) => (
                <span key={tag.name} className="whitespace-pre-wrap">
                  {tag.name} ·{" "}
                  {tag.before === null ? "∅" : JSON.stringify(tag.before)} →{" "}
                  {tag.after === null ? "∅" : JSON.stringify(tag.after)}
                  {tag.removed && (ru ? " · Удалить" : " · Remove")}
                </span>
              ))}
              {row.path ? (
                <span>
                  {ru ? "Путь" : "Path"} · {row.path.before} → {row.path.after}
                </span>
              ) : row.incomplete ||
                row.lyrics?.effect === "pending" ? null : row.tags.length ? (
                <span>{ru ? "Путь не изменится" : "Path unchanged"}</span>
              ) : (
                row.reason !== "missing" &&
                row.reason !== "pairProjection" && <span>{unchanged}</span>
              )}
            </div>
          ))}
          {plan.changedTarget ? (
            <p role="alert">
              {ru
                ? "Цель или состав альбома изменились. Отмените и выберите заново."
                : "Target or album positions changed. Cancel and choose again."}
            </p>
          ) : plan.confirmationBusy ? (
            <CommandReceipt
              locale={locale}
              receipt={{ status: "rejected", reason: "busy" }}
            />
          ) : plan.stale ? (
            <p role="alert">
              {ru
                ? "Данные изменились. Обновите предпросмотр."
                : "Data changed. Refresh the preview."}
            </p>
          ) : pendingLyrics ? (
            <p role="status">
              {ru
                ? "До готовности текста нельзя подтвердить изменения."
                : "Wait for the lyrics result before confirming changes."}
            </p>
          ) : blocked ? (
            <p role="alert">
              {ru
                ? "Применить целиком нельзя. Изменения заблокированы."
                : "Cannot apply the entire change. Nothing will be saved."}
            </p>
          ) : (
            <strong>
              {count
                ? `${ru ? "Файлов в плане" : "Files in plan"} · ${count}`
                : unchanged}
            </strong>
          )}
          {(plan.prepareLyrics || preparing) && !plan.stale && (
            <div className="grid gap-2 justify-items-start">
              <p className={ui.fieldHelp}>
                {ru
                  ? "Подготовка сохранит только результат поиска для этих данных и режима. Выбор и текущий файл не изменятся. Публикация не запустится."
                  : "Preparation saves only the lookup result for these inputs and mode. It leaves the selection and current file unchanged and does not start publication."}
              </p>
              {plan.prepareLyrics && (
                <AppButton
                  className="whitespace-normal"
                  isDisabled={preparing}
                  onPress={plan.prepareLyrics}
                >
                  {plan.rows.some((row) => row.lyrics?.retryable)
                    ? ru
                      ? "Повторить подготовку текста"
                      : "Retry lyrics preparation"
                    : ru
                      ? "Подготовить текст для предпросмотра"
                      : "Prepare lyrics for preview"}
                </AppButton>
              )}
              {preparing && (
                <AppButton onPress={plan.refresh}>
                  {ru ? "Проверить состояние текста" : "Check lyrics status"}
                </AppButton>
              )}
            </div>
          )}
          {plan.fullReplacement &&
            !blocked &&
            !pendingLyrics &&
            !plan.stale &&
            !plan.confirmationBusy && (
              <label>
                <input
                  type="checkbox"
                  checked={plan.fullReplacement.accepted}
                  onChange={(event) =>
                    plan.fullReplacement?.change(event.target.checked)
                  }
                />{" "}
                {ru
                  ? "Подтверждаю полную замену управляемых тегов для позиций с неизвестным источником по всему списку изменений, включая удаления."
                  : "I approve replacing all managed tags for positions with unknown origin according to the full diff, including deletions."}
              </label>
            )}
          <div className={ui.toolbar}>
            <AppButton onPress={plan.cancel}>
              {ru ? "Отмена" : "Cancel"}
            </AppButton>
            <AppButton onPress={plan.close}>
              {ru ? "Закрыть" : "Close"}
            </AppButton>
            {plan.stale || plan.confirmationBusy ? (
              <AppButton isDisabled={plan.changedTarget} onPress={plan.refresh}>
                {ru ? "Обновить" : "Refresh"}
              </AppButton>
            ) : (
              <AppButton
                variant="primary"
                isDisabled={
                  blocked ||
                  pendingLyrics ||
                  !/^[0-9a-f]{64}$/.test(plan.token) ||
                  plan.fullReplacement?.accepted === false
                }
                onPress={plan.confirm}
              >
                {plan.installation
                  ? ru
                    ? "Подтвердить установку"
                    : "Confirm installation"
                  : ru
                    ? "Подтвердить выбор"
                    : "Confirm selection"}
              </AppButton>
            )}
          </div>
        </Dialog>
      </Modal>
    </ModalOverlay>
  );
}

function trackLabel(track: Track) {
  return `${track.position} · ${track.title}`;
}

function choiceDetails(
  choice: Choice["choices"][number],
  locale: Locale,
  total?: number,
) {
  const ru = locale === "ru";
  const details: string[] = [];
  if (choice.saved) {
    details.push(
      ru
        ? "Каталог отключён, данные сохранены"
        : "Catalogue disabled, saved data",
    );
  }
  if (total !== undefined && total > 0) {
    details.push(
      ru
        ? `Связано треков: ${choice.covered} из ${total}`
        : `Linked tracks: ${choice.covered} of ${total}`,
    );
  }
  if (choice.unavailable) {
    details.push(
      ru ? "Нет точной связи с треком" : "No exact match for this track",
    );
  }
  return details.join(" · ");
}

function CurrentEdition({
  source,
  locale,
  total,
}: {
  source: Choice;
  locale: Locale;
  total?: number;
}) {
  const ru = locale === "ru";
  const { current, choices, disabled } = source;
  if (!current) {
    return (
      <p className={ui.fieldHelp}>
        {disabled
          ? ru
            ? "Источник не выбран. Связанные каталоги отключены."
            : "No source selected. Linked catalogues are disabled."
          : ru
            ? "Источник метаданных не выбран"
            : "No metadata source selected"}
      </p>
    );
  }
  const choice = choices.find((item) => item.id === current.id);
  const details = choice && choiceDetails(choice, locale, total);
  return (
    <div className="grid min-w-0 gap-1">
      <EditionCard edition={current} locale={locale} />
      {source.coverageGap && (
        <p>
          {ru
            ? "В принятом издании нет пары"
            : "No pair in the accepted edition"}
        </p>
      )}
      {details && <p className={ui.fieldHelp}>{details}</p>}
    </div>
  );
}

function Editions({
  source,
  locale,
  total,
  onDone,
}: {
  source: Choice;
  locale: Locale;
  total?: number;
  onDone?: () => void;
}) {
  const ru = locale === "ru";
  if (!source.choices.length) {
    return (
      <p className={ui.fieldHelp}>
        {ru ? "Нет связанных изданий" : "No linked editions"}
      </p>
    );
  }
  return (
    <div className="grid min-w-0 divide-y divide-[var(--line)]">
      {source.choices.map((choice) => {
        const { id, edition, unavailable } = choice;
        const summary = [
          edition.provider,
          edition.artist,
          edition.title,
          edition.year,
          edition.country,
          edition.catalog,
          choiceDetails(choice, locale, total),
        ];
        return (
          <details key={id} className="min-w-0 py-2">
            <summary className="cursor-pointer wrap-anywhere py-1 font-medium">
              {summary.filter(Boolean).join(" · ")}
            </summary>
            <div className="grid min-w-0 justify-items-start gap-2 py-2">
              <EditionCard edition={edition} locale={locale} />
              {source.pinned === id && (
                <>
                  <StatusBadge tone="info">
                    {ru ? "Закреплено" : "Pinned"}
                  </StatusBadge>
                  <p>
                    {ru
                      ? "Повторное закрепление может восстановить прерванную установку. Сначала проверьте последствия."
                      : "Pinning again may resume an interrupted installation. Review the effects first."}
                  </p>
                </>
              )}
              <AppButton
                size="sm"
                variant="primary"
                isDisabled={unavailable || source.busy}
                onPress={() => source.choose(id, onDone)}
              >
                {source.pinned === id
                  ? ru
                    ? "Проверить повторное закрепление"
                    : "Review pinning again"
                  : ru
                    ? "Закрепить издание"
                    : "Pin edition"}
              </AppButton>
            </div>
          </details>
        );
      })}
    </div>
  );
}

function AddTrackPin({
  tracks,
  locale,
  onClose,
}: {
  tracks: Track[];
  locale: Locale;
  onClose: () => void;
}) {
  const ru = locale === "ru";
  const [query, setQuery] = useState("");
  const [selected, setSelected] = useState("");
  const terms = query.toLowerCase().trim().split(/\s+/);
  const matches = tracks.filter((track) => {
    const label = trackLabel(track).toLowerCase();
    return terms.every((term) => label.includes(term));
  });
  const track = matches.find((item) => item.id === selected);

  return (
    <div className="grid min-w-0 gap-3 rounded-lg bg-[var(--raised)] p-3">
      <AppSearchField
        autoFocus
        label={
          ru ? "Название, диск или номер трека" : "Title, disc or track number"
        }
        value={query}
        onChange={(value) => {
          setQuery(value);
          setSelected("");
        }}
      />
      {matches.length ? (
        <label className="grid min-w-0 gap-1">
          <span className={ui.fieldLabel}>
            {ru ? "Треки без фиксации" : "Unpinned tracks"} · {matches.length}
          </span>
          <select
            className={ui.input}
            value={track?.id ?? ""}
            onChange={(event) => setSelected(event.target.value)}
          >
            <option value="">{ru ? "Выберите трек" : "Select a track"}</option>
            {matches.map((item) => (
              <option key={item.id} value={item.id}>
                {trackLabel(item)}
              </option>
            ))}
          </select>
        </label>
      ) : (
        <p role="status">{ru ? "Треки не найдены" : "No tracks found"}</p>
      )}
      {track && (
        <div key={track.id} className="min-w-0">
          <p className="wrap-anywhere font-semibold">{trackLabel(track)}</p>
          <CurrentEdition source={track} locale={locale} />
          <Editions source={track} locale={locale} onDone={onClose} />
        </div>
      )}
      <AppButton size="sm" className="justify-self-start" onPress={onClose}>
        {ru ? "Отмена" : "Cancel"}
      </AppButton>
    </div>
  );
}

export function MetadataSource({
  model,
  locale,
  openReview,
}: {
  model: MetadataSourceModel;
  locale: Locale;
  openReview?: () => void;
}) {
  const ru = locale === "ru";
  const [adding, setAdding] = useState(false);
  if ("retry" in model)
    return (
      <div role="alert" className={ui.toolbar}>
        {ru
          ? "Не удалось прочитать источники метаданных."
          : "Could not read metadata sources."}
        <AppButton size="sm" onPress={model.retry}>
          {ru ? "Повторить" : "Retry"}
        </AppButton>
      </div>
    );
  const { album, tracks, feedback } = model;
  const pins = tracks.filter((track) => track.pinned);
  const mixed =
    new Set(tracks.flatMap(({ current }) => (current ? [current.id] : [])))
      .size > 1;

  return (
    <section className={`${ui.panel} grid gap-4 p-4 text-sm`}>
      {model.preview && <SourceDialog plan={model.preview} locale={locale} />}
      <CommandReceipt
        receipt={model.receipt}
        locale={locale}
        showRequestId
        registrationOnly={!!model.review}
      />
      {model.receipt?.status === "saved" && model.review && (
        <div className="grid gap-2 justify-items-start">
          {model.review.status === "error" ? (
            <>
              <p role="alert">
                {ru
                  ? "Выбор сохранён. Не удалось прочитать состояние разбора альбома."
                  : "Selection saved. Could not read the album review status."}
              </p>
              <AppButton size="sm" onPress={model.review.retry}>
                {ru ? "Повторить чтение" : "Retry reading status"}
              </AppButton>
            </>
          ) : (
            <p role="status">
              {model.review.status === "loading"
                ? ru
                  ? "Выбор сохранён. Проверяем состояние разбора альбома…"
                  : "Selection saved. Checking album review status…"
                : model.review.status === "waiting"
                  ? ru
                    ? "Выбор сохранён. Установка ожидает разбора альбома. Ниже в разделе «Проверьте сопоставление альбома» отдельно подтвердите прежнее назначение. Повторно закреплять источник не нужно."
                    : "Selection saved. Installation is waiting for album review. Confirm the previous assignment separately under “Review album matching” below. No need to pin again."
                  : ru
                    ? "Активного разбора нет. Квитанция подтверждает выбор. Состояние установки файлов проверяйте отдельно."
                    : "No active review. The receipt confirms your selection. Check file installation separately."}
            </p>
          )}
          {model.review.status === "waiting" && openReview && (
            <AppButton size="sm" onPress={openReview}>
              {ru ? "Перейти к разбору альбома" : "Go to album review"}
            </AppButton>
          )}
        </div>
      )}
      {model.installation?.dismiss ? (
        <div className="grid gap-2 justify-items-start" role="alert">
          <p>
            {ru
              ? "Позиция или текущая публикация исчезла. Установка заблокирована. Закрытие оставит сохранённый выбор и остальные позиции без изменений."
              : "The position or current publication is missing. Installation is blocked. Closing preserves the saved selection and all other positions."}
          </p>
          <AppButton size="sm" onPress={model.installation.dismiss}>
            {ru ? "Закрыть без установки" : "Close without installing"}
          </AppButton>
        </div>
      ) : (
        model.installation && (
          <div className="grid gap-2 justify-items-start">
            <p role="status">
              {ru
                ? "Данные изменились или результат истёк. Выбор сохранён, файлы не установлены. Проверьте изменения заново."
                : "Inputs changed or the result expired. Selection saved, files not installed. Review the changes again."}
            </p>
            <AppButton size="sm" onPress={model.installation.preview}>
              {ru ? "Предпросмотр установки" : "Preview installation"}
            </AppButton>
          </div>
        )
      )}
      {model.resume && (
        <AppButton onPress={model.resume}>
          {ru ? "Вернуться к выбору источника" : "Resume source selection"}
        </AppButton>
      )}
      <div className="grid min-w-0 gap-2">
        <div className={ui.toolbar}>
          <h3 className={ui.sectionTitle}>
            {ru ? "Источник метаданных альбома" : "Album metadata source"}
          </h3>
          <StatusBadge tone={album.pinned ? "info" : "neutral"}>
            {album.pinned
              ? ru
                ? "Закреплено вручную"
                : "Manually pinned"
              : ru
                ? "Автоматически по приоритету"
                : "Automatic by priority"}
          </StatusBadge>
        </div>
        {feedback && (
          <p role={feedback === "saved" ? "status" : "alert"}>
            {feedback === "saved"
              ? ru
                ? "Выбор сохранён. Опубликованные файлы не изменены."
                : "Selection saved. Published files are unchanged."
              : feedback === "conflict"
                ? ru
                  ? "Данные изменились. Проверьте источники и выберите снова."
                  : "Sources changed. Review them and choose again."
                : ru
                  ? "Сохранение не подтверждено. Проверьте текущий выбор."
                  : "Save not confirmed. Check the current selection."}
          </p>
        )}
        <div className="min-w-0 rounded-lg border-s-4 border-[var(--accent)] bg-[var(--raised)] p-3">
          <CurrentEdition
            source={album}
            locale={locale}
            total={tracks.length}
          />
        </div>
        <div className={ui.toolbar}>
          {album.pinned && (
            <AppButton
              size="sm"
              isDisabled={album.busy}
              onPress={() => album.choose("")}
            >
              {ru ? "Вернуть автовыбор" : "Use automatic selection"}
            </AppButton>
          )}
          <a
            className="text-[var(--accent-strong)] underline"
            href={settingsTabHash("providers")}
          >
            {ru ? "Приоритеты каталогов" : "Catalogue priorities"}
          </a>
        </div>
      </div>
      <details className="min-w-0 border-t border-[var(--line)] pt-3">
        <summary className="cursor-pointer font-medium">
          {ru ? "Связанные издания" : "Linked editions"} ·{" "}
          {album.choices.length}
        </summary>
        <p className={`${ui.fieldHelp} mt-2`}>
          {ru
            ? "Раскройте издание, чтобы посмотреть данные и закрепить его. Поиск других связей продолжится."
            : "Expand an edition to review and pin it. The search for other matches continues."}
        </p>
        <Editions source={album} locale={locale} total={tracks.length} />
      </details>
      <div className="grid min-w-0 gap-3 border-t border-[var(--line)] pt-3">
        <div className={`${ui.toolbar} justify-between`}>
          <h4 className="font-semibold">
            {ru ? "Индивидуальные фиксации" : "Track pins"} · {pins.length}
          </h4>
          {!adding && pins.length < tracks.length && (
            <AppButton size="sm" onPress={() => setAdding(true)}>
              {ru ? "Добавить фиксацию" : "Add track pin"}
            </AppButton>
          )}
        </div>
        <p className={ui.fieldHelp}>
          {ru
            ? "Без фиксации трек наследует источник альбома. Своя фиксация заменяет и альбомные теги трека."
            : "Unpinned tracks inherit the album source. A track pin also overrides the album tags for that track."}
        </p>
        {mixed && (
          <p role="status" className="text-[var(--warning)]">
            {ru
              ? "Разные альбомные теги могут разделить альбом в проигрывателе."
              : "Different album tags may split this album in your player."}
          </p>
        )}
        {adding && (
          <AddTrackPin
            tracks={tracks.filter((track) => !track.pinned)}
            locale={locale}
            onClose={() => setAdding(false)}
          />
        )}
        {pins.map((track) => (
          <div
            key={track.id}
            className="grid min-w-0 gap-2 border-t border-[var(--line)] pt-3"
          >
            <div className={`${ui.toolbar} justify-between`}>
              <span className="wrap-anywhere font-medium">
                {trackLabel(track)}
              </span>
              <AppButton
                size="sm"
                variant="ghost"
                isDisabled={track.busy}
                aria-label={`${ru ? "Снять фиксацию" : "Remove pin"} · ${trackLabel(track)}`}
                onPress={() => track.choose("")}
              >
                {ru ? "Снять фиксацию" : "Remove pin"}
              </AppButton>
            </div>
            <CurrentEdition source={track} locale={locale} />
            <details key={track.pinned}>
              <summary className="cursor-pointer text-[var(--accent-strong)]">
                {ru ? "Изменить издание" : "Change edition"}
              </summary>
              <Editions source={track} locale={locale} />
            </details>
          </div>
        ))}
      </div>
    </section>
  );
}
