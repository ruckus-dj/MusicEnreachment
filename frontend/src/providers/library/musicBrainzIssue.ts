import type { MusicBrainzLookupIssueResponse } from "../../api/generated/client.schemas";
import type { Locale } from "../../ui/i18n/types";

type Issue = MusicBrainzLookupIssueResponse | null | undefined;

export function musicBrainzIssueText(
  locale: Locale,
  entity: "artist" | "recording",
  issue: Issue,
): string | undefined {
  if (!issue) return undefined;
  const subject =
    locale === "ru"
      ? entity === "artist"
        ? ["этого исполнителя", "этого исполнителя"]
        : ["эту запись", "этой записи"]
      : [
          entity === "artist" ? "this artist" : "this recording",
          entity === "artist" ? "this artist" : "this recording",
        ];
  if (issue.status === "not_found") {
    return locale === "ru"
      ? `MusicBrainz не нашёл ${subject[0]}. Существующие связи и файлы не изменены.`
      : `MusicBrainz could not find ${subject[0]}. Existing links and files are unchanged.`;
  }
  if (issue.status === "replacement_pending") {
    const replacement = issue.replacement_mbid
      ? ` (${issue.replacement_mbid})`
      : "";
    const text =
      locale === "ru"
        ? `MusicBrainz сообщает о замене ${subject[1]}${replacement}, но она не применена. Существующие связи и файлы не изменены.`
        : `MusicBrainz reports a replacement for ${subject[1]}${replacement}, but it has not been applied. Existing links and files are unchanged.`;
    return withMusicBrainzConflict(locale, text, issue.conflict_reason);
  }
  return undefined;
}

export function withMusicBrainzConflict(
  locale: Locale,
  text: string,
  reason?: string,
): string {
  if (!reason) return text;
  const ru = locale === "ru";
  switch (reason) {
    case "distinct_local_artist_owners":
    case "distinct_local_release_owners":
    case "distinct_local_recording_owners":
    case "distinct_local_track_owners":
      return `${text} ${ru ? "Новый MBID уже связан с другой записью медиатеки." : "The new MBID is already linked to a different library entry."}`;
    case "release_positions_unverified":
    case "shared_local_track":
      return `${text} ${ru ? "Не удалось подтвердить те же позиции в новом издании." : "The same track positions could not be verified in the replacement edition."}`;
    case "local_recording_conflict":
      return `${text} ${ru ? "Замена не согласуется с текущей привязкой записи к позиции." : "The replacement conflicts with an existing position’s recording link."}`;
    case "target_is_alias_or_cycle":
      return `${text} ${ru ? "Целевой MBID сам перенаправляет на другую запись." : "The target MBID itself points to another entry."}`;
    case "replacement_target_not_found":
      return `${text} ${ru ? "MusicBrainz не нашёл целевой MBID." : "MusicBrainz could not find the target MBID."}`;
    case "target_manually_retired":
      return `${text} ${ru ? "Связь с целевым изданием ранее была заменена вручную." : "The target edition’s link was previously replaced manually."}`;
    default:
      return `${text} ${ru ? "Текущая привязка требует ручной проверки." : "The existing link needs manual review."}`;
  }
}
