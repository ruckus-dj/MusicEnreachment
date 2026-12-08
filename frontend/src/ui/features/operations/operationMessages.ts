import { createNamespace } from "../../i18n/createNamespace";

export const operationMessages = createNamespace({
  en: {
    analyzeSource: "Analyze source",
    matchIncoming: "Match incoming files",
    removePublications: "Remove publications",
    removeArtist: "Remove artist",
    removeLibrary: "Remove library",
    staleScope: "Scope is out of date",
    removalStateRetry: "Removal is still pending",
    removalStateConflict: "Path conflict · review required",
    returnAndConfirm:
      "Return to the library and confirm the removal scope again",
    unknownTarget: "Unknown target",
  },
  ru: {
    analyzeSource: "Анализ исходника",
    matchIncoming: "Сопоставление входящих файлов",
    removePublications: "Удаление публикаций",
    removeArtist: "Удаление артиста",
    removeLibrary: "Удаление медиатеки",
    staleScope: "Область устарела",
    removalStateRetry: "Удаление не завершено",
    removalStateConflict: "Конфликт пути · требуется проверка",
    returnAndConfirm:
      "Вернуться в медиатеку и подтвердить область удаления заново",
    unknownTarget: "Неизвестный объект",
  },
});
