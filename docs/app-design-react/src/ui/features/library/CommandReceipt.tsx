import { AppButton } from "../../components/AppButton";
import type { Locale } from "../../i18n/types";
import type { IdentityCounts, IdentityIntent } from "./RecordingIdentity";

export type IdentityReceipt = IdentityCounts &
  IdentityIntent & {
    request_id: string;
  };

export type ReceiptState =
  | {
      status: "unknown";
      id: string;
      release_id?: string;
      notFound?: boolean;
      read: (id: string) => void;
    }
  | { status: "rejected"; reason?: "busy" }
  | {
      status: "saved";
      summary: string | Record<Locale, string>;
      identity?: IdentityReceipt;
      updated?: number;
      queued?: number;
      request_id?: string;
      release_id?: string;
      token?: string;
      changed?: number;
      new_manual?: number;
    };

export function CommandReceipt({
  receipt,
  locale,
  registrationOnly = false,
  showRequestId = false,
}: {
  receipt?: ReceiptState;
  locale: Locale;
  registrationOnly?: boolean;
  showRequestId?: boolean;
}) {
  if (!receipt) return null;
  const ru = locale === "ru";
  if (receipt.status === "unknown")
    return (
      <div role="alert" className="grid gap-2 justify-items-start">
        {ru
          ? "Ответ не получен. Закрытие не отменяет подтверждение."
          : "Response lost. Closing does not cancel the confirmation."}
        {showRequestId && (
          <span className="wrap-anywhere">
            {ru ? "ID запроса" : "Request ID"} · {receipt.id}
            {receipt.release_id && ` · ${receipt.release_id}`}
          </span>
        )}
        {receipt.notFound && (
          <p>
            {ru
              ? "Квитанция пока не найдена. Результат неизвестен. Повторите чтение без повторной отправки."
              : "Receipt not found yet. The outcome is unknown. Read again without resubmitting."}
          </p>
        )}
        <AppButton size="sm" onPress={() => receipt.read(receipt.id)}>
          {ru ? "Прочитать квитанцию" : "Read receipt"}
        </AppButton>
      </div>
    );
  if (receipt.status === "rejected" && receipt.reason === "busy")
    return (
      <p role="alert">
        {ru
          ? "Данные временно заняты. Изменения не сохранены. Повторите предпросмотр."
          : "Data is temporarily busy. Changes were not saved. Preview again."}
      </p>
    );
  if (receipt.status === "rejected")
    return (
      <p role="alert">
        {ru
          ? "Изменения не приняты. Повторите предпросмотр."
          : "Changes were rejected. Preview again."}
      </p>
    );
  return (
    <p role="status" className="wrap-anywhere">
      {ru ? "Сохранено" : "Saved"} ·{" "}
      {typeof receipt.summary === "string"
        ? receipt.summary
        : receipt.summary[locale]}
      {showRequestId && receipt.request_id && (
        <span className="block">
          {ru ? "ID запроса" : "Request ID"} · {receipt.request_id}
        </span>
      )}
      {receipt.identity && (
        <span className="block">
          {receipt.identity.release_id} · {receipt.identity.recording_id} ·{" "}
          {receipt.identity.provider} · {receipt.identity.current_id} →{" "}
          {receipt.identity.target_id}
          <br />
          {ru ? "Альбомов" : "Albums"} · {receipt.identity.affected_releases} ·{" "}
          {ru ? "Позиций" : "Positions"} · {receipt.identity.affected_positions}
          <br />
          {ru ? "ID запроса" : "Request ID"} · {receipt.identity.request_id}
        </span>
      )}
      {receipt.changed !== undefined && (
        <>
          {" "}
          · {ru ? "Изменено соответствий" : "Matches changed"} ·{" "}
          {receipt.changed}
        </>
      )}
      {receipt.new_manual !== undefined && (
        <>
          {" · "}
          {ru ? "Новых ручных назначений" : "New manual assignments"} ·{" "}
          {receipt.new_manual}
        </>
      )}
      {receipt.queued !== undefined && (
        <span className="block">
          {ru
            ? "Зарегистрировано для установки"
            : "Registered for installation"}{" "}
          · {receipt.queued} ·{" "}
          {ru
            ? "Установка проверяется отдельно."
            : "Check installation separately."}
        </span>
      )}
      {!registrationOnly &&
        receipt.queued === undefined &&
        receipt.updated !== undefined && (
          <>
            {" · "}
            {receipt.updated === 0
              ? ru
                ? "Файлы не изменены"
                : "Files unchanged"
              : `${ru ? "Обновлено файлов" : "Files updated"} · ${receipt.updated}`}
          </>
        )}
      {" · "}
      {ru
        ? "Для обратного изменения нужны новый предпросмотр и подтверждение, если изменение доступно."
        : "Reversing this change, if available, requires a new preview and confirmation."}
    </p>
  );
}
