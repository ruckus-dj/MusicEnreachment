import { createNamespace } from "../../../ui/i18n/createNamespace";
import type { Locale } from "../../../ui/i18n/types";

export const sourcesMessages = createNamespace({
  en: {
    sourceAdded:
      "Source added to the prototype. No server directory was opened or scanned; a work directory is required only before staged processing.",
    connectedFolders: "Connected directories",
    nameColumn: "Name",
    pathColumn: "Path",
    modeColumn: "Processing mode",
    policyColumn: "Source policy",
    availabilityColumn: "Availability",
    checkedColumn: "Last checked",
    actionsColumn: "Actions",
    workDirectory: "Shared work directory",
    configure: "Configure",
    configureInSettings: "Configure in Settings",
    notChecked: "Not checked · fixture",
    available: "Available",
    unavailable: "Unavailable",
    checkUnavailable:
      "Source unavailable in the fixed fixture; no filesystem check was performed.",
    scan: "Scan and process",
    scanStarted:
      "Inventory scan completed for {path}; processing started for {count} file records.",
    noInventory:
      "The fixed inventory contains no file records for this source.",
    outputResetCancelled:
      "Changing the publication directory cancelled this step. Retry it to continue.",
    statusBlocked: "Blocked · work directory required",
    fingerprintFailed:
      "Could not calculate this file’s audio fingerprint. Retry this step.",
    copyPathUnavailable: "Source path unavailable",
    cleanupCopyFailed: "The temporary copy could not be cleaned up.",
    cleanupBatchFailed: "One or more temporary copies could not be cleaned up.",
    rootRemoved: "Source removed from the prototype inventory.",
    backToSources: "Back to sources",
    sourceNotFound: "Source not found",
    lastSuccessfulScan: "Last successful scan",
    inventory: "Inventory",
    neverScanned: "Not scanned yet",
    inventoryCount: "Inventory records: {count}",
    scanFailedFixture:
      "This demo source fails its first scan to show retry behavior. Retry to scan it again.",
  },
  ru: {
    sourceAdded:
      "Источник добавлен в макет. Серверный каталог не открывался и не сканировался; рабочая папка требуется только перед обработкой через копию.",
    connectedFolders: "Подключённые каталоги",
    nameColumn: "Имя",
    pathColumn: "Путь",
    modeColumn: "Режим обработки",
    policyColumn: "Политика источника",
    availabilityColumn: "Доступность",
    checkedColumn: "Последняя проверка",
    actionsColumn: "Действия",
    workDirectory: "Общая рабочая папка",
    configure: "Настроить",
    configureInSettings: "Настроить в Настройках",
    notChecked: "Не проверен · фикстура",
    available: "Доступен",
    unavailable: "Недоступен",
    checkUnavailable:
      "Источник недоступен в фиксированных данных; файловая система не проверялась.",
    scan: "Сканировать и обработать",
    scanStarted:
      "Сканирование инвентаря {path} завершено; обработка начата для записей о файлах: {count}.",
    noInventory:
      "В фиксированном инвентаре для этого источника нет записей о файлах.",
    outputResetCancelled:
      "Шаг отменён при смене каталога публикации. Чтобы продолжить, повторите этот шаг.",
    statusBlocked: "Заблокировано · требуется рабочая папка",
    fingerprintFailed:
      "Не удалось рассчитать аудиоотпечаток файла. Повторите этот шаг.",
    copyPathUnavailable: "Путь в источнике недоступен",
    cleanupCopyFailed: "Не удалось очистить временную копию.",
    cleanupBatchFailed:
      "Не удалось очистить одну или несколько временных копий.",
    rootRemoved: "Источник удалён из инвентаря макета.",
    backToSources: "К списку источников",
    sourceNotFound: "Источник не найден",
    lastSuccessfulScan: "Последнее успешное сканирование",
    inventory: "Инвентарь",
    neverScanned: "Ещё не сканировался",
    inventoryCount: "Записей в инвентаре: {count}",
    scanFailedFixture:
      "Первый скан этого демонстрационного источника завершается ошибкой, чтобы показать повтор. Запустите сканирование ещё раз.",
  },
});

export type SourceMessageKey = keyof typeof sourcesMessages.en;

export function sourceMessage(
  locale: Locale,
  key: SourceMessageKey,
  values: Record<string, string | number> = {},
): string {
  return sourcesMessages[locale][key].replace(
    /\{([^}]+)\}/g,
    (_, name: string) => String(values[name] ?? `{${name}}`),
  );
}
