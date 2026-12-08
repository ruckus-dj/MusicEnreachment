import { createNamespace } from "../../../ui/i18n/createNamespace";
import type { Locale } from "../../../ui/i18n/types";

const trackMessages = createNamespace({
  en: {
    available: "Available",
    unavailable: "Unavailable",
    metadataChanged: "Metadata changed · {count} changes",
    metadataMatches: "Metadata matches the publication",
    fileChangedOutside: "File changed outside MeloTrove",
    noFileChangesMarked: "No file changes marked",
    linkedRecording: "Linked recording",
    unlinkedRecording: "No linked recording",
    noProviderHint: "None",
    localChangesHelp:
      "Local metadata is compared with the last successful publication.",
    fileChanged: "Changed outside the application",
    fileMissing: "Missing",
    publicationRootUnavailable:
      "Publication directory unavailable; file presence could not be determined",
    noDeviations: "No deviations reported",
    fileStateNotChecked: "File state not checked",
  },
  ru: {
    available: "Доступен",
    unavailable: "Недоступен",
    metadataChanged: "Метаданные изменились · изменений: {count}",
    metadataMatches: "Метаданные совпадают с публикацией",
    fileChangedOutside: "Файл изменён вне MeloTrove",
    noFileChangesMarked: "Изменения файла не отмечены",
    linkedRecording: "Связанная композиция",
    unlinkedRecording: "Нет связи с композицией",
    noProviderHint: "Нет",
    localChangesHelp:
      "Локальные метаданные сравниваются с последней успешной публикацией.",
    fileChanged: "Изменён вне приложения",
    fileMissing: "Отсутствует",
    publicationRootUnavailable:
      "Выходной каталог недоступен; наличие файла не установлено",
    noDeviations: "Отклонений не отмечено",
    fileStateNotChecked: "Состояние файла не проверено",
  },
});

type TrackMessage = keyof typeof trackMessages.en;

export function trackMessage(locale: Locale, key: TrackMessage) {
  return trackMessages[locale][key];
}

export function formatTrackMessage(
  locale: Locale,
  key: TrackMessage,
  values: Record<string, string | number>,
) {
  return trackMessage(locale, key).replace(/\{([^}]+)\}/g, (_, name: string) =>
    String(values[name] ?? `{${name}}`),
  );
}
