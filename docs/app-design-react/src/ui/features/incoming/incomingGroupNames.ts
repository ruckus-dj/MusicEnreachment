import type { Locale } from "../../i18n/types";
import type { IncomingGroupName } from "./IncomingListModel";
import {
  type IncomingMessage,
  incomingMessage,
} from "./incomingOverviewMessages";

function incomingGroupNameText(
  name: IncomingGroupName | string,
  locale: Locale,
) {
  if (typeof name === "string") return name;
  if (name.album)
    return name.path ? `${name.album} · ${name.path}` : name.album;
  if (!name.path) return incomingMessage(locale, "sourcePathUnavailable");
  if (!name.otherFiles) return name.path;
  const category = new Intl.PluralRules(locale).select(name.otherFiles);
  const key: IncomingMessage =
    category === "one"
      ? "remainingFilesOne"
      : category === "few"
        ? "remainingFilesFew"
        : category === "many"
          ? "remainingFilesMany"
          : "remainingFilesOther";
  return `${name.path} ${incomingMessage(locale, key, { count: name.otherFiles })}`;
}

/** Keep the same unique names in the overview table and in its move menus. */
export function incomingGroupNames(
  rows: readonly { name: IncomingGroupName | string }[],
  locale: Locale,
) {
  const counts = new Map<string, number>();
  const names = rows.map(({ name }) => {
    const text = incomingGroupNameText(name, locale);
    const key = text.normalize("NFC").toLowerCase();
    counts.set(key, (counts.get(key) ?? 0) + 1);
    return { text, key };
  });
  const numbers = new Map<string, number>();
  return names.map(({ text, key }) => {
    if ((counts.get(key) ?? 0) < 2) return text;
    const number = (numbers.get(key) ?? 0) + 1;
    numbers.set(key, number);
    return incomingMessage(locale, "repeatedGroupName", { name: text, number });
  });
}
