import { createNamespace } from "../../../ui/i18n/createNamespace";

export const operationsDemoMessages = createNamespace({
  en: {
    signalsTrack: "Signals · position 06",
    recoveryTrack: "Northern Lines · position 01",
    writeAccessFailure: "EACCES: no write access to the temporary directory",
    mandatoryArtistSearchTimeout:
      "The MusicBrainz artist search required for matching timed out.",
    prepareAgain:
      "A retry prepares the result again. It does not force a republish.",
    knownTargetMissingResult:
      "The known target file is present, but its result record is missing.",
    recoveryFailed:
      "Recovery validation failed. Use an ordinary full retry instead.",
    recoveryRegistered:
      "The checked result was registered as the current publication.",
    removalSucceeded: "The confirmed removal scope was completed.",
    removalStale:
      "Removal stopped because the confirmed scope is out of date. Review and confirm the current scope again.",
    removalRetry:
      "Removal is incomplete. Retry to verify the managed path and finish removal; an unavailable path is not treated as an absent file.",
    removalConflict:
      "The file changed or the managed path is occupied by another file or publication. It was not touched; review the publication before retrying.",
  },
  ru: {
    signalsTrack: "Signals · позиция 06",
    recoveryTrack: "Northern Lines · позиция 01",
    writeAccessFailure: "EACCES: нет записи во временном каталоге",
    mandatoryArtistSearchTimeout:
      "Истекло время ожидания поиска исполнителя в MusicBrainz, необходимого для сопоставления.",
    prepareAgain:
      "Повтор заново подготавливает результат и не является принудительной перепубликацией.",
    knownTargetMissingResult:
      "Известный целевой файл установлен, но запись результата отсутствует.",
    recoveryFailed:
      "Проверка восстановления не пройдена. Выполните обычный полный повтор.",
    recoveryRegistered:
      "Проверенный результат зарегистрирован как текущая публикация.",
    removalSucceeded: "Удаление в подтверждённой области выполнено.",
    removalStale:
      "Удаление остановлено: подтверждённая область устарела. Проверьте и подтвердите актуальную область заново.",
    removalRetry:
      "Удаление не завершено. Повторите попытку для проверки управляемого пути и завершения удаления; недоступный путь не считается отсутствующим файлом.",
    removalConflict:
      "Файл изменился или управляемый путь занят другим файлом или публикацией. Он не затронут; проверьте публикацию перед повтором.",
  },
});
