import { incomingMessage } from "../../../ui/features/incoming/incomingOverviewMessages";
import { matchingMessage } from "../../../ui/features/matching/matchingWorkspaceMessages";
import type { Locale } from "../../../ui/i18n/types";
import { publicationNoticeMessage } from "./publicationNoticeMessages";

type NoticeParams = Record<string, string | number>;

export type UiNotice =
  | {
      namespace: "matching";
      id:
        | "unavailable"
        | "alreadyAssigned"
        | "assigned"
        | "addFailed"
        | "candidateChanged"
        | "candidateChangeNotice"
        | "planPublished"
        | "linksSavedFilesUnchanged";
      params?: NoticeParams;
    }
  | {
      namespace: "publication";
      id: "applySuccess";
      params: { count: number; linkCount: number };
    }
  | {
      namespace: "incoming";
      id: "automaticPublished";
      params: { count: number };
    }
  | { namespace: "incoming"; id: "nothingToPublish" }
  | {
      namespace: "library";
      id: "localReleaseCreated";
      params: { title: string; count: number; checks: number };
    }
  | {
      namespace: "library";
      id: "localReleaseSelected";
      params: { title: string };
    };

export function formatUiNotice(locale: Locale, notice: UiNotice): string {
  switch (notice.namespace) {
    case "matching":
      if (notice.id === "planPublished") {
        return `${matchingMessage(locale, "published", { count: notice.params?.count ?? 0 })}${notice.params?.linkedCount ? ` ${matchingMessage(locale, "linksSaved", { count: notice.params.linkedCount })}` : ""} ${matchingMessage(locale, "unchangedSources")}`;
      }
      if (notice.id === "linksSavedFilesUnchanged") {
        return `${matchingMessage(locale, "linksSaved", { count: notice.params?.count ?? 0 })} ${matchingMessage(locale, "filesUnchanged")}`;
      }
      return matchingMessage(locale, notice.id, notice.params);
    case "publication":
      return [
        publicationNoticeMessage(locale, "published", {
          count: notice.params.count,
        }),
        ...(notice.params.linkCount
          ? [
              publicationNoticeMessage(locale, "linksSaved", {
                count: notice.params.linkCount,
              }),
            ]
          : []),
        publicationNoticeMessage(locale, "unchanged"),
      ].join(" ");
    case "incoming":
      return notice.id === "automaticPublished"
        ? incomingMessage(locale, "automaticNotice", notice.params)
        : incomingMessage(locale, "noAutomaticNotice");
    case "library":
      if (notice.id === "localReleaseCreated") {
        const { title, count, checks } = notice.params;
        return locale === "ru"
          ? `Создан релиз «${title}». Сопоставление подтверждено вручную, Local закреплён. Привязано файлов — ${count}. Других групп в очереди на проверку — ${checks}.`
          : `Created “${title}”. Match confirmed manually and Local pinned. Files linked: ${count}. Other groups queued for review: ${checks}.`;
      }
      return locale === "ru"
        ? `Для сопоставления входящих выбрано издание Local «${notice.params.title}».`
        : `Local release “${notice.params.title}” selected for incoming matching.`;
  }
}
