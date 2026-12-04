import { useId } from "react";

export interface MusicBrainzBasicAuthProps {
  enabled: boolean;
  configured: boolean;
  username: string;
  password: string;
  disabled?: boolean;
  error?: string;
  onEnabledChange: (value: boolean) => void;
  onUsernameChange: (value: string) => void;
  onPasswordChange: (value: string) => void;
}

export function MusicBrainzBasicAuthFields({
  locale,
  auth,
}: {
  locale: "en" | "ru";
  auth: MusicBrainzBasicAuthProps;
}) {
  const id = useId();
  const text =
    locale === "ru"
      ? {
          enabled: "Использовать HTTP Basic Auth",
          username: "Имя пользователя",
          password: "Пароль",
          saved: "Учётные данные сохранены (значения скрыты).",
          help: "Для Basic Auth требуется HTTPS. Для изменения укажите имя пользователя и пароль.",
        }
      : {
          enabled: "Use HTTP Basic Auth",
          username: "Username",
          password: "Password",
          saved: "Credentials saved (values hidden).",
          help: "Basic Auth requires HTTPS. Enter both username and password to change credentials.",
        };
  const inputClass =
    "min-h-9 w-full rounded-[var(--control-radius)] border border-[var(--control)] bg-[var(--surface)] px-2 py-1 text-sm text-[var(--ink)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--focus)]";
  return (
    <div className="grid gap-2">
      <label className="flex min-h-8 w-fit items-center gap-2 text-sm text-[var(--ink)]">
        <input
          type="checkbox"
          checked={auth.enabled}
          disabled={auth.disabled}
          onChange={(event) =>
            auth.onEnabledChange(event.currentTarget.checked)
          }
          className="size-4 accent-[var(--accent)]"
        />
        {text.enabled}
      </label>
      {auth.enabled && (
        <>
          <p className="m-0 text-sm text-[var(--muted)]">
            {auth.configured ? `${text.saved} ${text.help}` : text.help}
          </p>
          <div className="grid gap-1">
            <label
              htmlFor={`${id}-username`}
              className="text-sm font-medium text-[var(--ink)]"
            >
              {text.username}
            </label>
            <input
              id={`${id}-username`}
              value={auth.username}
              disabled={auth.disabled}
              autoComplete="off"
              onChange={(event) =>
                auth.onUsernameChange(event.currentTarget.value)
              }
              className={inputClass}
            />
          </div>
          <div className="grid gap-1">
            <label
              htmlFor={`${id}-password`}
              className="text-sm font-medium text-[var(--ink)]"
            >
              {text.password}
            </label>
            <input
              id={`${id}-password`}
              type="password"
              value={auth.password}
              disabled={auth.disabled}
              autoComplete="new-password"
              onChange={(event) =>
                auth.onPasswordChange(event.currentTarget.value)
              }
              className={inputClass}
            />
          </div>
        </>
      )}
      {auth.error && (
        <p role="alert" className="m-0 text-sm text-[var(--error)]">
          {auth.error}
        </p>
      )}
    </div>
  );
}
