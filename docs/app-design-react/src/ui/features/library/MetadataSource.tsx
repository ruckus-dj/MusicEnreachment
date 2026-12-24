import { useState } from "react";
import { AppButton } from "../../components/AppButton";
import { AppSearchField } from "../../components/AppSearchField";
import {
  EditionCard,
  type EditionInfo,
  editionDetails,
  editionLabel,
} from "../../components/EditionCard";
import { StatusBadge } from "../../components/StatusBadge";
import { ui } from "../../components/uiStyles";
import type { Locale } from "../../i18n/types";
import { settingsTabHash } from "../settings/settingsRoute";

type Choice = {
  current: EditionInfo;
  pinned?: string;
  choices: {
    id: string;
    edition: EditionInfo;
    unavailable: boolean;
    saved: boolean;
  }[];
  choose: (value: string) => void;
};

type Track = Choice & { id: string; position: string; title: string };

export type MetadataSourceModel = {
  album: Choice;
  tracks: Track[];
};

function trackLabel(track: Track) {
  return `${track.position} · ${track.title}`;
}

function Editions({
  source,
  locale,
  onDone,
}: {
  source: Choice;
  locale: Locale;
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
      {source.choices.map(({ id, edition, saved, unavailable }) => (
        <details key={id} className="min-w-0 py-2">
          <summary className="cursor-pointer wrap-anywhere py-1 font-medium">
            {editionLabel(edition)} {editionDetails(edition)}
            {saved && (ru ? " · сохранено" : " · saved")}
            {unavailable &&
              (ru ? " · неполное издание" : " · incomplete edition")}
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
                isDisabled={unavailable}
                onPress={() => {
                  source.choose(id);
                  onDone?.();
                }}
              >
                {ru ? "Закрепить издание" : "Pin edition"}
              </AppButton>
            )}
          </div>
        </details>
      ))}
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
  const { album, tracks } = model;
  const [adding, setAdding] = useState(false);
  const pins = tracks.filter((track) => track.pinned);
  const mixed = new Set(tracks.map((track) => track.current.provider)).size > 1;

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
        <div className="min-w-0 rounded-lg border-s-4 border-[var(--accent)] bg-[var(--raised)] p-3">
          <EditionCard edition={album.current} locale={locale} />
        </div>
        <div className={ui.toolbar}>
          {album.pinned && (
            <AppButton size="sm" onPress={() => album.choose("")}>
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
        <Editions source={album} locale={locale} />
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
                aria-label={`${ru ? "Снять фиксацию" : "Remove pin"} · ${trackLabel(track)}`}
                onPress={() => track.choose("")}
              >
                {ru ? "Снять фиксацию" : "Remove pin"}
              </AppButton>
            </div>
            <EditionCard edition={track.current} locale={locale} />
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
