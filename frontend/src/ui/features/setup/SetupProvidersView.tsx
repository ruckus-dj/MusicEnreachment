import type { ReactNode } from "react";
import type { MusicBrainzBasicAuthProps } from "./MusicBrainzBasicAuthFields";
import {
  SetupMusicBrainzFields,
  type SetupMusicBrainzLocale,
  type SetupMusicBrainzMode,
  type SetupMusicBrainzVerification,
} from "./SetupMusicBrainzFields";

const copy = {
  en: { lrclibEnabled: "LRCLIB enabled" },
  ru: { lrclibEnabled: "LRCLIB включён" },
};

type SetupProvidersVerification = SetupMusicBrainzVerification;

interface SetupProvidersViewProps {
  locale: SetupMusicBrainzLocale;
  mode: SetupMusicBrainzMode;
  /** Raw draft text; the parent owns persistence and verification. */
  baseURL: string;
  verification: SetupProvidersVerification;
  /** Failure text from the last check; presence overrides `verification`. */
  verificationError?: string;
  verificationPending?: boolean;
  lrclib?: {
    enabled: boolean;
    onChange: (enabled: boolean) => void;
  };
  /** Optional provider-specific form; the parent owns its execution. */
  acoustID?: ReactNode;
  disabled?: boolean;
  basicAuth?: MusicBrainzBasicAuthProps;
  verifyDisabled?: boolean;
  /** Runs an explicit MusicBrainz connection check. */
  onVerify?: () => void;
  /** Requests a check after the URL field loses focus. */
  onBaseURLBlur?: () => void;
  onModeChange: (mode: "public" | "self-hosted") => void;
  onBaseURLChange: (value: string) => void;
}

export function SetupProvidersView({
  locale,
  mode,
  baseURL,
  verification,
  verificationError,
  verificationPending,
  lrclib,
  acoustID,
  disabled,
  basicAuth,
  verifyDisabled,
  onVerify,
  onBaseURLBlur,
  onModeChange,
  onBaseURLChange,
}: SetupProvidersViewProps) {
  const text = copy[locale];
  return (
    <section className="grid gap-2 border-t border-[var(--line)] pt-3">
      <fieldset
        className="m-0 grid min-w-0 gap-2 border-0 p-0"
        disabled={disabled}
      >
        <SetupMusicBrainzFields
          locale={locale}
          mode={mode}
          baseURL={baseURL}
          verification={verification}
          verificationError={verificationError}
          verificationPending={verificationPending}
          disabled={disabled}
          basicAuth={basicAuth}
          verifyDisabled={verifyDisabled}
          onVerify={onVerify}
          onBaseURLBlur={onBaseURLBlur}
          onModeChange={onModeChange}
          onBaseURLChange={onBaseURLChange}
        />
        {lrclib && (
          <label className="flex min-h-8 w-fit cursor-pointer items-center gap-2 text-sm text-[var(--ink)] pointer-coarse:min-h-10">
            <input
              type="checkbox"
              checked={lrclib.enabled}
              disabled={disabled}
              onChange={(event) => lrclib.onChange(event.currentTarget.checked)}
              className="size-4 accent-[var(--accent)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--focus)] disabled:cursor-not-allowed"
            />
            <span>{text.lrclibEnabled}</span>
          </label>
        )}
        {acoustID}
      </fieldset>
    </section>
  );
}
