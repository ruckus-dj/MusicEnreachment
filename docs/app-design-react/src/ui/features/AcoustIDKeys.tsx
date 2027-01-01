import { useId, useRef, useState } from "react";
import { AppButton } from "../components/AppButton";
import { AppIcon } from "../components/AppIcon";

type AcoustIDChange =
  | { application_key?: string; user_key?: string }
  | "application"
  | "user";

export type AcoustIDResult =
  | "saved"
  | "deleted"
  | "conflict"
  | "rejected"
  | "unavailable"
  | "failed"
  | "refreshFailed";

export interface AcoustIDModel {
  hasApplication: boolean;
  hasUser: boolean;
  verified?: boolean;
  write: (change: AcoustIDChange) => AcoustIDResult | Promise<AcoustIDResult>;
}

export function acoustIDStatus(
  application: boolean | undefined,
  user: boolean | undefined,
  verified: boolean | undefined,
) {
  if (application && user) return verified ? "verified" : "unverified";
  return application || user ? "incomplete" : "missing";
}

const copy = {
  en: {
    title: "AcoustID (optional)",
    help: "AcoustID receives an audio fingerprint. The audio file stays local. Since January 1, 2027, AcoustID requires both keys. Enter them together the first time. To replace one, leave the other field blank.",
    register: "Register an AcoustID application",
    personal: "Get your personal AcoustID key",
    docs: "API documentation",
    terms: "Commercial use terms",
    free: "Free AcoustID use is intended for non-commercial projects.",
    application: "AcoustID application key",
    user: "AcoustID user key",
    stored: "Key saved (value hidden).",
    missing: "Key is missing. AcoustID lookup is unavailable.",
    verified: "AcoustID keys verified.",
    unverified: "The saved pair has not been verified.",
    save: "Save AcoustID keys",
    deleteApplication: "Delete AcoustID application key",
    deleteUser: "Delete AcoustID user key",
    saved: "AcoustID keys saved.",
    deleted: "AcoustID key deleted.",
    rejected: "AcoustID requires a valid pair. Check both keys and try again.",
    conflict: "Settings changed. Review the saved keys and try again.",
    unavailable: "AcoustID verification is unavailable. Try again later.",
    failed: "Could not update AcoustID keys.",
    refreshFailed: "Change accepted. Reload to see the saved key status.",
  },
  ru: {
    title: "AcoustID (необязательно)",
    help: "AcoustID получает аудиоотпечаток. Аудиофайл остаётся на устройстве. С 1 января 2027 года AcoustID требует оба ключа. В первый раз введите их вместе. Для замены одного ключа оставьте второе поле пустым.",
    register: "Зарегистрировать приложение AcoustID",
    personal: "Получить личный ключ AcoustID",
    docs: "Документация API",
    terms: "Условия коммерческого использования",
    free: "Бесплатный доступ к AcoustID только для некоммерческих проектов.",
    application: "Ключ приложения AcoustID",
    user: "Личный ключ AcoustID",
    stored: "Ключ сохранён (значение скрыто).",
    missing: "Ключ не задан. Поиск AcoustID недоступен.",
    verified: "Ключи AcoustID проверены.",
    unverified: "Сохранённая пара ключей не проверена.",
    save: "Сохранить ключи AcoustID",
    deleteApplication: "Удалить ключ приложения AcoustID",
    deleteUser: "Удалить личный ключ AcoustID",
    saved: "Ключи AcoustID сохранены.",
    deleted: "Ключ AcoustID удалён.",
    rejected: "AcoustID требует действующую пару. Проверьте оба ключа.",
    conflict: "Настройки изменились. Проверьте ключи и повторите попытку.",
    unavailable: "Проверка AcoustID временно недоступна. Попробуйте позже.",
    failed: "Не удалось изменить ключи AcoustID.",
    refreshFailed: "Изменение принято. Обновите страницу для проверки.",
  },
};

export function AcoustIDKeys({
  locale,
  model,
  disabled,
}: {
  locale: "en" | "ru";
  model: AcoustIDModel;
  disabled?: boolean;
}) {
  const text = copy[locale];
  const id = useId();
  const [draft, setDraft] = useState({ application: "", user: "" });
  const [result, setResult] = useState<AcoustIDResult>();
  const revision = useRef(0);
  const application = draft.application.trim();
  const user = draft.user.trim();
  const complete = model.hasApplication && model.hasUser;
  const showStatus = complete && !application && !user && !disabled;
  const canSave =
    !disabled &&
    Boolean(application || user) &&
    !(application && user && (model.hasApplication || model.hasUser)) &&
    (model.hasApplication || Boolean(application)) &&
    (model.hasUser || Boolean(user));
  const error = result && result !== "saved" && result !== "deleted";

  function submit(change: AcoustIDChange) {
    if (disabled) return;
    const submitted = revision.current;
    setResult(undefined);
    function finish(outcome: AcoustIDResult) {
      if (revision.current !== submitted) return;
      if (
        outcome === "saved" ||
        outcome === "deleted" ||
        outcome === "refreshFailed"
      ) {
        setDraft((current) =>
          typeof change === "string"
            ? { ...current, [change]: "" }
            : { application: "", user: "" },
        );
      }
      setResult(outcome);
    }
    const outcome = model.write(change);
    if (typeof outcome === "string") finish(outcome);
    else void outcome.then(finish, () => finish("failed"));
  }

  function save() {
    if (!canSave) return;
    submit({
      ...(application && { application_key: draft.application }),
      ...(user && { user_key: draft.user }),
    });
  }

  return (
    <section
      className="grid min-w-0 gap-2 text-sm text-[var(--ink)]"
      aria-labelledby={`${id}-heading`}
    >
      <h3 id={`${id}-heading`} className="m-0 font-semibold">
        {text.title}
      </h3>
      <p id={`${id}-help`} className="m-0 text-[var(--muted)]">
        {text.help}
      </p>
      <div className="flex flex-wrap gap-x-3 gap-y-1">
        <a
          href="https://acoustid.org/new-application"
          target="_blank"
          rel="noreferrer"
        >
          {text.register}
        </a>
        <a href="https://acoustid.org/api-key" target="_blank" rel="noreferrer">
          {text.personal}
        </a>
        <a
          href="https://acoustid.org/webservice"
          target="_blank"
          rel="noreferrer"
        >
          {text.docs}
        </a>
        <a href="https://acoustid.biz/" target="_blank" rel="noreferrer">
          {text.terms}
        </a>
      </div>
      <p className="m-0 text-[var(--muted)]">{text.free}</p>
      {(["application", "user"] as const).map((kind) => {
        const field = `${id}-${kind}`;
        const stored =
          kind === "application" ? model.hasApplication : model.hasUser;
        return (
          <div className="grid max-w-lg min-w-0 gap-1" key={kind}>
            <label htmlFor={field}>{text[kind]}</label>
            <div className="flex min-w-0 gap-2">
              <input
                id={field}
                type="password"
                autoComplete="new-password"
                maxLength={4096}
                disabled={disabled}
                placeholder={stored ? "••••••••••••" : undefined}
                value={draft[kind]}
                aria-invalid={result === "rejected" || undefined}
                aria-describedby={`${id}-help ${field}-status${error ? ` ${id}-result` : ""}`}
                onChange={(event) => {
                  revision.current++;
                  setResult(undefined);
                  setDraft({ ...draft, [kind]: event.currentTarget.value });
                }}
                onKeyDown={(event) => {
                  if (event.key !== "Enter" || event.nativeEvent.isComposing)
                    return;
                  event.preventDefault();
                  save();
                }}
                className="min-h-9 min-w-0 flex-1 rounded-[var(--control-radius)] border border-[var(--control)] bg-[var(--surface)] px-2 focus-visible:outline-2 focus-visible:outline-[var(--focus)] aria-invalid:border-[var(--error)]"
              />
              {stored && (
                <AppButton
                  variant="icon"
                  isDisabled={disabled}
                  onPress={() => submit(kind)}
                >
                  <AppIcon name="trash" />
                  <span className="sr-only">
                    {kind === "application"
                      ? text.deleteApplication
                      : text.deleteUser}
                  </span>
                </AppButton>
              )}
            </div>
            <span
              id={`${field}-status`}
              className="text-xs text-[var(--muted)]"
            >
              {stored ? text.stored : text.missing}
            </span>
          </div>
        );
      })}
      <div className="flex flex-wrap items-center gap-2">
        <AppButton isDisabled={!canSave} onPress={save}>
          {text.save}
        </AppButton>
        {showStatus && !error && (
          <span role="status" className="flex items-center gap-1">
            {model.verified && <AppIcon name="check" />}
            {model.verified ? text.verified : text.unverified}
          </span>
        )}
      </div>
      {result && (
        <p
          id={`${id}-result`}
          role={error ? "alert" : "status"}
          className={error ? "m-0 text-[var(--error)]" : "m-0"}
        >
          {text[result]}
        </p>
      )}
    </section>
  );
}
