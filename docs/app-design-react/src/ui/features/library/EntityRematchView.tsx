import { useId, useState } from "react";
import { AppButton } from "../../components/AppButton";
import type { Locale } from "../../i18n/types";

export type EntityRematchModel = {
  locale: Locale;
  kind: "artist" | "recording";
  input: string;
  candidate?: { label: string; mbid: string };
  busy: boolean;
  error?: string;
  onChange: (value: string) => void;
  onLoad: () => void;
  onConfirm: () => void;
  onDismiss: () => void;
};

export function EntityRematchView(model: EntityRematchModel) {
  const [open, setOpen] = useState(false);
  const id = useId();
  const ru = model.locale === "ru";
  const title = ru
    ? model.kind === "artist"
      ? "Перепривязать исполнителя"
      : "Перепривязать запись"
    : model.kind === "artist"
      ? "Rematch artist"
      : "Rematch recording";
  if (!open)
    return <AppButton onPress={() => setOpen(true)}>{title}</AppButton>;
  return (
    <section className="my-2 grid min-w-0 gap-3" aria-label={title}>
      <label htmlFor={id} className="font-medium">
        {ru ? "MBID MusicBrainz" : "MusicBrainz MBID"}
      </label>
      <input
        id={id}
        className="min-h-10 w-full rounded border border-[var(--line)] bg-[var(--surface)] px-3"
        value={model.input}
        disabled={model.busy}
        onChange={(event) => model.onChange(event.target.value)}
      />
      <div>
        <AppButton
          isDisabled={model.busy || !model.input.trim()}
          onPress={model.onLoad}
        >
          {ru ? "Проверить" : "Check candidate"}
        </AppButton>
      </div>
      {model.busy && <p role="status">{ru ? "Выполняется…" : "Working…"}</p>}
      {model.error && (
        <p role="alert" className="text-[var(--error)] wrap-anywhere">
          {model.error}
        </p>
      )}
      {model.candidate && (
        <div className="grid gap-2 border-t border-[var(--line)] pt-3">
          <p className="wrap-anywhere">{model.candidate.label}</p>
          <p className="wrap-anywhere">{model.candidate.mbid}</p>
          <div>
            <AppButton isDisabled={model.busy} onPress={model.onConfirm}>
              {ru ? "Подтвердить замену" : "Confirm replacement"}
            </AppButton>
          </div>
        </div>
      )}
      <div>
        <AppButton
          isDisabled={model.busy}
          onPress={() => {
            model.onDismiss();
            setOpen(false);
          }}
        >
          {ru ? "Отмена" : "Cancel"}
        </AppButton>
      </div>
    </section>
  );
}
