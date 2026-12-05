import { useId, useState } from "react";
import { Dialog, Modal, ModalOverlay } from "react-aria-components";
import { AppButton } from "../../components/AppButton";
import type { Locale } from "../../i18n/types";

export type ReleaseRematchPosition = {
  id: string;
  label: string;
  selectedTargetId?: string;
  choices: readonly { id: string; label: string }[];
};

/** The host owns the loaded candidate, mapping, preview and their invalidation. */
export type ReleaseRematchModel = {
  locale: Locale;
  candidate: string;
  positions: readonly ReleaseRematchPosition[] | null;
  preview: { summary: string } | null;
  busy: boolean;
  progress?: string;
  error?: string;
  onCandidateChange: (value: string) => void;
  onLoad: () => void;
  onSelect: (positionId: string, targetId: string) => void;
  onPreview: () => void;
  onConfirm: () => void;
  onDismiss: () => void;
};

const copy = {
  en: {
    title: "Rematch release",
    intro:
      "Choose an exact MusicBrainz release and match every retained local position to a compatible position on it.",
    candidate: "MusicBrainz release MBID or URL",
    load: "Load release",
    loading: "Working…",
    positions: "Match local positions",
    select: "Choose a target position",
    none: "No compatible positions",
    empty: "There are no retained positions to match.",
    preview: "Preview replacement",
    confirm: "Confirm replacement",
    safety:
      "Local files, CURRENT and your overrides stay in place. The MusicBrainz release link and selected position links will be replaced.",
    cancel: "Cancel",
  },
  ru: {
    title: "Перепривязать издание",
    intro:
      "Выберите точное издание MusicBrainz и сопоставьте каждую сохранённую локальную позицию с совместимой позицией в нём.",
    candidate: "MBID или ссылка на издание MusicBrainz",
    load: "Загрузить издание",
    loading: "Выполняется…",
    positions: "Сопоставление локальных позиций",
    select: "Выберите позицию",
    none: "Нет совместимых позиций",
    empty: "Нет сохранённых позиций для сопоставления.",
    preview: "Предпросмотр замены",
    confirm: "Подтвердить замену",
    safety:
      "Локальные файлы, CURRENT и ваши переопределения сохранятся. Связь с изданием MusicBrainz и выбранные связи позиций будут заменены.",
    cancel: "Отмена",
  },
} as const;

export function ReleaseRematchView(model: ReleaseRematchModel) {
  const [open, setOpen] = useState(false);
  const candidateId = useId();
  const text = copy[model.locale];
  const complete =
    model.positions?.every(
      (position) =>
        position.selectedTargetId &&
        position.choices.some(
          (choice) => choice.id === position.selectedTargetId,
        ),
    ) ?? false;
  const dismiss = () => {
    if (model.busy) return;
    setOpen(false);
    model.onDismiss();
  };
  return (
    <>
      <AppButton onPress={() => setOpen(true)}>{text.title}</AppButton>
      <ModalOverlay
        isOpen={open}
        onOpenChange={(next) => {
          if (!next) dismiss();
        }}
        isDismissable={!model.busy}
        isKeyboardDismissDisabled={model.busy}
        className="fixed inset-0 z-50 grid place-items-start justify-center overflow-y-auto bg-[rgb(0_0_0/0.5)] p-3 sm:place-items-center sm:p-6"
      >
        <Modal className="max-h-[min(88dvh,900px)] w-full max-w-2xl overflow-y-auto rounded-[var(--radius)] border border-[var(--line)] bg-[var(--surface)] p-5 text-[var(--ink)] shadow-[0_24px_64px_rgb(0_0_0/0.26)]">
          <Dialog
            aria-label={text.title}
            className="grid min-w-0 gap-4 outline-none"
          >
            <header>
              <h2 className="m-0 text-lg font-semibold">{text.title}</h2>
              <p className="mt-2 text-sm">{text.intro}</p>
            </header>
            <div className="grid gap-2">
              <label htmlFor={candidateId} className="font-medium">
                {text.candidate}
              </label>
              <input
                id={candidateId}
                className="min-h-10 w-full rounded border border-[var(--line)] bg-[var(--surface)] px-3"
                value={model.candidate}
                disabled={model.busy}
                onChange={(event) =>
                  model.onCandidateChange(event.target.value)
                }
              />
              <div>
                <AppButton
                  isDisabled={model.busy || !model.candidate.trim()}
                  onPress={model.onLoad}
                >
                  {text.load}
                </AppButton>
              </div>
            </div>
            {model.busy && (
              <p role="status">{model.progress || text.loading}</p>
            )}
            {model.error && (
              <p role="alert" className="text-[var(--error)] wrap-anywhere">
                {model.error}
              </p>
            )}
            {model.positions !== null && (
              <section className="grid gap-3" aria-label={text.positions}>
                <h3 className="m-0 font-semibold">{text.positions}</h3>
                {model.positions.length === 0 && <p>{text.empty}</p>}
                {model.positions.map((position) => (
                  <label key={position.id} className="grid gap-1">
                    <span>{position.label}</span>
                    <select
                      className="min-h-10 w-full rounded border border-[var(--line)] bg-[var(--surface)] px-3"
                      value={position.selectedTargetId ?? ""}
                      disabled={model.busy || position.choices.length === 0}
                      onChange={(event) =>
                        model.onSelect(position.id, event.target.value)
                      }
                    >
                      <option value="">
                        {position.choices.length ? text.select : text.none}
                      </option>
                      {position.choices.map((choice) => (
                        <option key={choice.id} value={choice.id}>
                          {choice.label}
                        </option>
                      ))}
                    </select>
                  </label>
                ))}
                <div>
                  <AppButton
                    isDisabled={model.busy || !complete}
                    onPress={model.onPreview}
                  >
                    {text.preview}
                  </AppButton>
                </div>
              </section>
            )}
            {model.preview && complete && (
              <section className="grid gap-2 border-t border-[var(--line)] pt-4">
                <h3 className="m-0 font-semibold">{text.preview}</h3>
                <p className="wrap-anywhere">{model.preview.summary}</p>
                <p>{text.safety}</p>
                <div>
                  <AppButton isDisabled={model.busy} onPress={model.onConfirm}>
                    {text.confirm}
                  </AppButton>
                </div>
              </section>
            )}
            <div>
              <AppButton isDisabled={model.busy} onPress={dismiss}>
                {text.cancel}
              </AppButton>
            </div>
          </Dialog>
        </Modal>
      </ModalOverlay>
    </>
  );
}
