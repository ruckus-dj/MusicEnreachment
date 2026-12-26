import { useState } from "react";
import { AppButton } from "../../components/AppButton";
import type { Locale } from "../../i18n/types";

export type AlbumReviewModel = {
  revision: string;
  reason: "track_missing" | "assignment_unconfirmed" | "replacement_blocked";
  positions: { id: string; label: string }[];
  editions?: { id: string; label: string; current: boolean }[];
  loadFailed: boolean;
  onConfirm: (
    editionId?: string,
  ) => Promise<"confirmed" | "conflict" | "localOutputUnconfirmed">;
  onRefresh: () => Promise<void>;
};

const copy = {
  en: {
    title: "Review album matching",
    track_missing: "A track is missing from the catalogue edition.",
    assignment_unconfirmed:
      "The previous track matching could not be verified.",
    replacement_blocked: "The album could not safely switch editions.",
    positions: "Affected positions",
    edition: "Album edition",
    keep: "Keep previous matching",
    confirm: "Confirm matching",
    pin: "Pin this edition for the album",
    loading: "Loading linked editions…",
    loadFailed: "Could not load linked editions.",
    localOutputUnconfirmed:
      "There isn’t enough information to compare the published file’s tags and path with the Local edition. The review remains open. You can choose a linked MusicBrainz edition.",
    conflict:
      "The album changed or the edition does not cover every published position. Refresh the release and review your choice.",
    failed: "Could not confirm matching. Try again.",
    refreshFailed: "Could not refresh the release. Reload before continuing.",
    refresh: "Refresh release",
  },
  ru: {
    title: "Проверьте сопоставление альбома",
    track_missing: "В издании каталога отсутствует трек.",
    assignment_unconfirmed:
      "Не удалось проверить прежнее сопоставление треков.",
    replacement_blocked: "Безопасно заменить издание альбома не удалось.",
    positions: "Затронутые позиции",
    edition: "Издание альбома",
    keep: "Сохранить прежнее сопоставление",
    confirm: "Подтвердить сопоставление",
    pin: "Закрепить это издание за альбомом",
    loading: "Загружаем связанные издания…",
    loadFailed: "Не удалось загрузить связанные издания.",
    localOutputUnconfirmed:
      "Недостаточно данных, чтобы сравнить теги и путь опубликованного файла с данными издания Local. Проверка остаётся открытой. Можно выбрать связанное издание MusicBrainz.",
    conflict:
      "Альбом изменился или в издании есть не все опубликованные позиции. Обновите релиз и проверьте выбор.",
    failed: "Не удалось подтвердить сопоставление. Попробуйте ещё раз.",
    refreshFailed: "Не удалось обновить релиз. Повторите обновление.",
    refresh: "Обновить релиз",
  },
};

export function AlbumReviewView({
  locale,
  review,
}: {
  locale: Locale;
  review: AlbumReviewModel;
}) {
  const t = copy[locale];
  const [selected, setSelected] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<
    "conflict" | "localOutputUnconfirmed" | "failed" | "refreshFailed"
  >();
  const current = review.editions?.find((edition) => edition.current);
  const reload =
    review.loadFailed || error === "conflict" || error === "refreshFailed";

  async function submit() {
    let refreshing = reload;
    setBusy(true);
    try {
      if (!refreshing) {
        const result = await review.onConfirm(selected || undefined);
        if (result !== "confirmed") {
          setError(result);
          return;
        }
        refreshing = true;
      }
      await review.onRefresh();
      setSelected("");
      setError(undefined);
    } catch {
      setError(refreshing ? "refreshFailed" : "failed");
    } finally {
      setBusy(false);
    }
  }

  return (
    <section
      className="grid min-w-0 gap-2 rounded-lg border border-[var(--line)] bg-[var(--raised)] p-3 wrap-anywhere"
      aria-label={t.title}
    >
      <h2 className="font-semibold">{t.title}</h2>
      <p>{t[review.reason]}</p>
      <p>{t.positions}</p>
      <ul className="list-disc ps-5">
        {review.positions.map(({ id, label }) => (
          <li key={id}>{label}</li>
        ))}
      </ul>
      {review.loadFailed ? (
        <p role="alert">{t.loadFailed}</p>
      ) : review.editions ? (
        <label className="grid min-w-0 gap-1">
          {t.edition}
          <select
            className="min-h-9 w-full rounded border border-[var(--line)] bg-[var(--surface)] px-2"
            value={selected}
            disabled={busy || reload}
            onChange={(event) => {
              setSelected(event.target.value);
              setError(undefined);
            }}
          >
            <option value="">
              {current ? `${t.keep} · ${current.label}` : t.keep}
            </option>
            {review.editions
              .filter((edition) => !edition.current)
              .map(({ id, label }) => (
                <option key={id} value={id}>
                  {label}
                </option>
              ))}
          </select>
        </label>
      ) : (
        <p role="status">{t.loading}</p>
      )}
      {error && <p role="alert">{t[error]}</p>}
      <div>
        <AppButton
          isDisabled={busy || (!review.editions && !reload)}
          onPress={submit}
        >
          {reload ? t.refresh : selected ? t.pin : t.confirm}
        </AppButton>
      </div>
    </section>
  );
}
