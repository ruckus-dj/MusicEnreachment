import { useState } from "react";
import { AppButton } from "../../components/AppButton";
import { AppSearchField } from "../../components/AppSearchField";
import { EditionCard, type EditionInfo } from "../../components/EditionCard";
import { StatusBadge } from "../../components/StatusBadge";
import { ui } from "../../components/uiStyles";
import type { Locale } from "../../i18n/types";
import { settingsTabHash } from "../settings/settingsRoute";

type Choice = {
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
  feedback?: "saved" | "conflict" | "uncertain";
  album: Choice;
  tracks: Track[];
};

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
              {source.pinned === id ? (
                <StatusBadge tone="info">
                  {ru ? "Закреплено" : "Pinned"}
                </StatusBadge>
              ) : (
                <AppButton
                  size="sm"
                  variant="primary"
                  isDisabled={unavailable || source.busy}
                  onPress={() => source.choose(id, onDone)}
                >
                  {ru ? "Закрепить издание" : "Pin edition"}
                </AppButton>
              )}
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
}: {
  model: MetadataSourceModel;
  locale: Locale;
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
