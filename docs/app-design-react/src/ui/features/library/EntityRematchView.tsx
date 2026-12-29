import { useId, useState } from "react";
import { AppButton } from "../../components/AppButton";
import type { Locale } from "../../i18n/types";
import { CommandReceipt, type ReceiptState } from "./CommandReceipt";
import {
  completeIdentity,
  IdentityDetails,
  type IdentityIntent,
  type IdentityPreview,
  matchesIntent,
} from "./RecordingIdentity";

export type EntityRematchModel = {
  locale: Locale;
  kind: "artist" | "recording";
  input: string;
  candidate?: { label: string; mbid?: string };
  catalog?: {
    value?: IdentityIntent["provider"];
    change: (value: IdentityIntent["provider"] | undefined) => void;
  };
  alternatives?: { id: string; label: string }[];
  receipt?: ReceiptState;
  affected?: { id: string; label: string }[];
  preview?: IdentityPreview;
  intent?: IdentityIntent;
  onLookup?: () => void;
  operation?: {
    operation_id: string;
    state: "queued" | "running" | "failed" | "succeeded";
    read: (id: string) => void;
  };
  manual?: { accepted: boolean; change: (value: boolean) => void };
  onCancel?: () => void;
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
  const recording = model.kind === "recording";
  const operation =
    recording && model.intent?.provider === "musicbrainz"
      ? model.operation
      : undefined;
  const waiting =
    operation?.state === "queued" || operation?.state === "running";
  const verified = () =>
    !operation &&
    !!model.preview &&
    completeIdentity(model.preview, model.intent);
  const related = !!model.preview && matchesIntent(model.preview, model.intent);
  const missingBinding = recording && model.preview?.method_before === "";
  const staleSelection =
    missingBinding &&
    related &&
    Array.isArray(model.preview?.blockers) &&
    model.preview.blockers.some((item) => item?.code === "binding_changed");
  const lookup =
    recording &&
    related &&
    model.intent?.provider === "musicbrainz" &&
    model.preview &&
    !model.preview.token &&
    Array.isArray(model.preview.blockers) &&
    model.preview.blockers.length > 0 &&
    model.preview.blockers.every((b) => b?.code === "target_unverified") &&
    model.onLookup;
  const allowed = () =>
    !recording ||
    (!!model.preview &&
      verified() &&
      (!model.preview.needs_approval || model.manual?.accepted === true));
  const title = recording
    ? ru
      ? "Сменить идентичность записи"
      : "Change recording identity"
    : ru
      ? "Перепривязать исполнителя"
      : "Rematch artist";
  if (!open || model.receipt?.status === "unknown")
    return (
      <>
        <AppButton
          isDisabled={model.receipt?.status === "unknown"}
          onPress={() => setOpen(true)}
        >
          {title}
        </AppButton>
        <CommandReceipt
          receipt={model.receipt}
          locale={model.locale}
          showRequestId={recording}
        />
      </>
    );
  return (
    <section className="my-2 grid min-w-0 gap-3" aria-label={title}>
      {model.receipt?.status === "rejected" &&
        model.receipt.reason === "busy" && (
          <CommandReceipt receipt={model.receipt} locale={model.locale} />
        )}
      {recording && model.catalog && (
        <label className="grid min-w-0 gap-2">
          {ru ? "Каталог" : "Catalogue"}
          <select
            className="min-h-10 w-full rounded border border-[var(--line)] bg-[var(--surface)] px-3"
            value={model.catalog.value ?? ""}
            disabled={model.busy}
            onChange={(event) => {
              const value = event.target.value;
              model.catalog?.change(
                value === "local" || value === "musicbrainz"
                  ? value
                  : undefined,
              );
            }}
          >
            <option value="">
              {ru ? "Выберите каталог" : "Choose catalogue"}
            </option>
            <option value="local">Local</option>
            <option value="musicbrainz">MusicBrainz</option>
          </select>
        </label>
      )}
      {model.alternatives ? (
        <label className="grid min-w-0 gap-2">
          {title}
          <select
            className="min-h-10 w-full rounded border border-[var(--line)] bg-[var(--surface)] px-3"
            value={model.input}
            disabled={model.busy}
            onChange={(event) => model.onChange(event.target.value)}
          >
            <option value="">
              {ru ? "Выберите запись" : "Choose recording"}
            </option>
            {model.alternatives.map((item) => (
              <option key={item.id} value={item.id}>
                {staleSelection && item.id === model.input
                  ? ru
                    ? "Выбор устарел"
                    : "Selection out of date"
                  : item.label}
              </option>
            ))}
          </select>
        </label>
      ) : (
        <>
          <label htmlFor={id} className="font-medium">
            {recording
              ? ru
                ? "ID записи"
                : "Recording ID"
              : ru
                ? "MBID MusicBrainz"
                : "MusicBrainz MBID"}
          </label>
          <input
            id={id}
            className="min-h-10 w-full rounded border border-[var(--line)] bg-[var(--surface)] px-3"
            value={model.input}
            disabled={model.busy}
            onChange={(event) => model.onChange(event.target.value)}
          />
        </>
      )}
      <div>
        <AppButton
          isDisabled={
            model.busy ||
            waiting ||
            !model.input.trim() ||
            (recording && !!model.catalog && !model.catalog.value)
          }
          onPress={model.onLoad}
        >
          {ru ? "Проверить" : "Check candidate"}
        </AppButton>
      </div>
      {model.busy && <p role="status">{ru ? "Выполняется…" : "Working…"}</p>}
      {lookup && !operation && (
        <div>
          <AppButton onPress={lookup} isDisabled={model.busy}>
            {ru
              ? "Загрузить карточку записи MusicBrainz"
              : "Load MusicBrainz recording card"}
          </AppButton>
        </div>
      )}
      {operation && (
        <div className="grid gap-2 justify-items-start wrap-anywhere">
          <p role="status">
            {operation.state === "queued"
              ? ru
                ? "Загрузка в очереди"
                : "Lookup queued"
              : operation.state === "running"
                ? ru
                  ? "Карточка загружается"
                  : "Loading recording card"
                : operation.state === "failed"
                  ? ru
                    ? "Загрузка не удалась. Проверьте цель заново."
                    : "Lookup failed. Check the target again."
                  : ru
                    ? "Карточка загружена. Проверьте запись заново перед подтверждением."
                    : "Card loaded. Check the recording again before confirming."}
            {" · "}
            {operation.operation_id}
          </p>
          {waiting && (
            <AppButton onPress={() => operation.read(operation.operation_id)}>
              {ru ? "Проверить состояние загрузки" : "Check lookup status"}
            </AppButton>
          )}
        </div>
      )}
      {recording && model.preview && !related && (
        <p role="alert">
          {ru
            ? "Предпросмотр не соответствует выбору. Проверьте запись заново."
            : "Preview does not match your selection. Check the recording again."}
        </p>
      )}
      {recording && model.preview && related && (
        <IdentityDetails
          plan={model.preview}
          intent={model.intent}
          labels={model.affected}
          locale={model.locale}
        />
      )}
      {model.error && (
        <p role="alert" className="text-[var(--error)] wrap-anywhere">
          {model.error}
        </p>
      )}
      {model.candidate && (
        <div className="grid gap-2 border-t border-[var(--line)] pt-3">
          {!missingBinding && (
            <p className="wrap-anywhere">{model.candidate.label}</p>
          )}
          {!missingBinding && model.candidate.mbid && (
            <p className="wrap-anywhere">{model.candidate.mbid}</p>
          )}
          {recording && verified() && (
            <p>
              {ru
                ? "Изменится связь записи с одним каталогом во всех перечисленных альбомах. UUID медиатеки, пары, источники, фиксации, правки и явные очистки сохранятся. Аудио и файлы не изменятся. Теги и пути показаны для будущей публикации."
                : "The recording binding changes in one catalogue across all listed albums. Library UUID, pairs, sources, pins, edits and explicit clears are preserved. Audio and files stay unchanged. Tags and paths describe future publication."}
            </p>
          )}
          {recording && !missingBinding && model.preview?.needs_approval && (
            <label>
              <input
                type="checkbox"
                checked={model.manual?.accepted ?? false}
                disabled={!model.manual || model.busy || !verified()}
                onChange={(event) => model.manual?.change(event.target.checked)}
              />{" "}
              {ru
                ? "Разрешаю заменить прежнюю ручную связь записи во всех перечисленных альбомах"
                : "Allow replacing the manual recording binding across all listed albums"}
            </label>
          )}
          <div>
            <AppButton
              isDisabled={model.busy || !!model.error || !allowed()}
              onPress={() => {
                if (!allowed() || model.busy || model.error) return;
                model.onConfirm();
                if (recording) setOpen(false);
              }}
            >
              {recording
                ? ru
                  ? "Подтвердить смену записи"
                  : "Confirm identity change"
                : ru
                  ? "Подтвердить замену"
                  : "Confirm replacement"}
            </AppButton>
          </div>
        </div>
      )}
      <div>
        <AppButton
          isDisabled={model.busy}
          onPress={() => {
            (model.onCancel ?? model.onDismiss)();
            setOpen(false);
          }}
        >
          {ru ? "Отмена" : "Cancel"}
        </AppButton>
        {model.onCancel && (
          <AppButton
            isDisabled={model.busy}
            onPress={() => {
              model.onDismiss();
              setOpen(false);
            }}
          >
            {ru ? "Закрыть с черновиком" : "Close and keep draft"}
          </AppButton>
        )}
      </div>
    </section>
  );
}
