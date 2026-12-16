import { useId } from "react";
import { Button as AriaButton, type ButtonProps } from "react-aria-components";
import {
  type ManualReleasePreparationMessageKey,
  type ManualReleasePreparationViewProps,
  manualReleasePreparationMessage,
} from "./manualReleasePreparationContract";

function Button({ className, ...props }: ButtonProps) {
  return (
    <AriaButton
      {...props}
      className={`inline-flex h-9 cursor-pointer items-center justify-center gap-1.5 rounded-lg border border-[var(--line)] bg-[var(--surface)] px-3 text-sm font-medium text-[var(--ink)] hover:border-[var(--control)] hover:bg-[var(--raised)] active:bg-[var(--raised)] disabled:cursor-not-allowed disabled:border-[var(--line)] disabled:bg-[var(--raised)] disabled:text-[var(--muted)] focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:outline-offset-0 pointer-coarse:h-10 ${className ?? ""}`}
    />
  );
}

export function ManualReleasePreparationView({
  locale,
  compact = false,
  value,
  disabled = false,
  pending = false,
  prepared = false,
  prepareDisabled = false,
  errors = [],
  onValueChange,
  onPrepare,
}: ManualReleasePreparationViewProps & { compact?: boolean }) {
  const id = useId();
  const message = (
    key: ManualReleasePreparationMessageKey,
    values?: Record<string, string | number>,
  ) => manualReleasePreparationMessage(locale, key, values);
  const canPrepare = Boolean(
    value.trim() && !pending && !disabled && !prepareDisabled,
  );

  const form = (
    <form
      className="flex flex-wrap gap-2"
      onSubmit={(event) => {
        event.preventDefault();
        if (canPrepare) onPrepare();
      }}
    >
      <label className="sr-only" htmlFor={`${id}-value`}>
        {message("releaseMBIDOrURL")}
      </label>
      <input
        id={`${id}-value`}
        aria-describedby={`${id}-description`}
        className="min-h-9 min-w-0 flex-[1_1_12rem] rounded-lg border border-[var(--control)] bg-[var(--surface)] px-3 text-sm text-[var(--ink)] placeholder:text-[var(--muted)] hover:border-[var(--ink)] focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:outline-offset-0 max-[600px]:text-base pointer-coarse:min-h-11"
        value={value}
        disabled={pending || disabled}
        onChange={(event) => onValueChange(event.target.value)}
      />
      <Button type="submit" isDisabled={!canPrepare}>
        {message("prepareRelease")}
      </Button>
    </form>
  );
  const description = (
    <p id={`${id}-description`} className="m-0 text-sm text-[var(--muted)]">
      {compact
        ? locale === "ru"
          ? "Введите MBID издания или ссылку на его страницу на MusicBrainz."
          : "Enter the release MBID or its official MusicBrainz URL."
        : message("selectReleaseDescription")}
    </p>
  );
  return (
    <section
      className="grid min-w-0 content-start gap-2"
      aria-labelledby={`${id}-title`}
    >
      {compact ? (
        <details>
          <summary
            id={`${id}-title`}
            className="w-fit cursor-pointer rounded-sm py-2 text-sm font-medium hover:underline focus-visible:outline-2 focus-visible:outline-[var(--accent)] pointer-coarse:py-3"
          >
            {locale === "ru"
              ? "Указать MBID или ссылку MusicBrainz"
              : "Use a MusicBrainz MBID or link"}
          </summary>
          <div className="grid min-w-0 gap-2 pt-1">
            {description}
            {form}
          </div>
        </details>
      ) : (
        <>
          <h2 id={`${id}-title`} className="m-0 text-sm font-semibold">
            {message("selectReleaseTitle")}
          </h2>
          {description}
          {form}
        </>
      )}
      {pending ? (
        <p role="status" className="mt-2">
          {message("preparingRelease")}
        </p>
      ) : null}
      {errors.map((error) =>
        error.onRetry ? (
          <div
            role="alert"
            className="mt-2 space-y-2 text-[var(--error)]"
            key={error.id}
          >
            <p>{error.message}</p>
            <Button onPress={error.onRetry}>
              {message("refreshOperation")}
            </Button>
          </div>
        ) : (
          <p role="alert" className="mt-2 text-[var(--error)]" key={error.id}>
            {error.message}
          </p>
        ),
      )}
      {prepared ? (
        <p role="status" className="mt-2">
          {message("releasePrepared")}
        </p>
      ) : null}
    </section>
  );
}
