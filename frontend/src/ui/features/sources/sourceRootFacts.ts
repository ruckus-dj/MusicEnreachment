import type { Locale } from "../../i18n/types";
import { sourceMessage } from "./sourceMessages";

export type SourceAvailability = "available" | "unavailable" | "unknown";

export type SourceInventoryFacts = {
  /** Omit before the first successful scan. Zero is a published empty inventory. */
  count?: number;
  path?: string;
  stale?: boolean;
};

const language = (locale: Locale) => (locale === "ru" ? "ru-RU" : "en-US");

export function sourceScanDate(locale: Locale, timestamp: string) {
  return new Intl.DateTimeFormat(language(locale), {
    dateStyle: "short",
    timeStyle: "short",
  }).format(new Date(timestamp));
}

export function sourceInventoryLabel(
  locale: Locale,
  { count }: SourceInventoryFacts,
) {
  if (count === undefined) return sourceMessage(locale, "neverScanned");
  const tag = language(locale);
  const category = new Intl.PluralRules(tag).select(count);
  const key =
    category === "one"
      ? "fileCountOne"
      : locale !== "ru"
        ? "fileCountOther"
        : category === "few"
          ? "fileCountFew"
          : "fileCountMany";
  return sourceMessage(locale, key, {
    count: new Intl.NumberFormat(tag).format(count),
  });
}
