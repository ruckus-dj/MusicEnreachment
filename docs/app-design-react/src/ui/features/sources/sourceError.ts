import type { Locale } from "../../i18n/types";
import { type SourceMessageKey, sourceMessage } from "./sourceMessages";

/** Safe diagnostics or semantic copy keys; adapters classify transport errors. */
export type SourceError = (
  | {
      type: "message";
      key: SourceMessageKey;
      values?: Record<string, string | number>;
    }
  | { type: "diagnostic"; message: string }
) & { prefix?: SourceError; suffix?: SourceError };

export function renderSourceError(error: SourceError, locale: Locale): string {
  const message =
    error.type === "diagnostic"
      ? error.message
      : sourceMessage(locale, error.key, error.values);
  return [
    error.prefix && renderSourceError(error.prefix, locale),
    message,
    error.suffix && renderSourceError(error.suffix, locale),
  ]
    .filter(Boolean)
    .join(" ");
}
