import type { AggregateDisposition } from "../../../ui/features/library/AggregatePublicationPreviewView";
import type { Locale } from "../../../ui/i18n/types";
import type { IncomingFiles } from "../incoming/incomingModel";
import { individualPublicationDetails } from "../publication/individualPublicationDetails";
import type { ReceiptPublicationRow } from "./demoReceiptPublicationTypes";
import type {
  MatchingReceiptPublicationNotice,
  MatchingReceiptPublicationRow,
} from "./matchingReceiptPublication";

const copy = {
  en: {
    notices: {
      "matchingReceipt.releaseMissing":
        "The release for this saved result was not found.",
      "matchingReceipt.receiptEmpty": "This saved result has no positions.",
      "matchingReceipt.requestedPositionMissing":
        "The requested position is not in this saved result.",
      "matchingReceipt.duplicatePosition":
        "The same position appears more than once.",
      "matchingReceipt.positionMissing":
        "The saved position is no longer in the release.",
      "matchingReceipt.positionNotIncluded":
        "Position excluded from this publication.",
      "matchingReceipt.sourceNotChosen":
        "Choose one linked file for this position.",
      "matchingReceipt.sourceOutsideReceipt":
        "The chosen file is not part of this saved result.",
      "matchingReceipt.sourceUnlinked":
        "The chosen file is not linked to this position.",
      "matchingReceipt.sourceMissing":
        "The chosen file is no longer available.",
      "matchingReceipt.sourceUnavailable": "The chosen file is unavailable.",
      "matchingReceipt.formatUnsupported":
        "This file format cannot be published in the current destination.",
      "matchingReceipt.currentPathMissing":
        "The current publication has no recorded path; it cannot be replaced here.",
      "matchingReceipt.outputPathMissing":
        "The planned output path is not defined.",
      "matchingReceipt.willCreate": "A new publication will be created.",
      "matchingReceipt.willReplace":
        "The current publication will be replaced with better-quality audio.",
      "matchingReceipt.alreadyCurrent":
        "The current publication already uses this file.",
      "matchingReceipt.sameSourceDigest":
        "The chosen file has the same audio digest as the current publication.",
      "matchingReceipt.blocked": "This position cannot be published.",
      "matchingReceipt.qualityNotBetter":
        "The chosen file is not strictly better than the current publication.",
      "matchingReceipt.qualityUnavailable":
        "Audio quality cannot be compared, so the current publication is unchanged.",
      "matchingReceipt.transcodeNotProven":
        "Lossy transcoding is not proof of better audio.",
      "matchingReceipt.apply.previewMismatch":
        "The preview does not belong to this saved result.",
      "matchingReceipt.apply.receiptMissing":
        "The saved matching result no longer exists.",
      "matchingReceipt.apply.receiptChanged":
        "The saved matching result changed after the preview.",
      "matchingReceipt.apply.stateChanged":
        "The preview is stale; prepare it again.",
      "matchingReceipt.apply.blocked": "The position could not be published.",
    } satisfies Record<MatchingReceiptPublicationNotice, string>,
  },
  ru: {
    notices: {
      "matchingReceipt.releaseMissing":
        "Издание для этого сохранённого результата не найдено.",
      "matchingReceipt.receiptEmpty":
        "В этом сохранённом результате нет позиций.",
      "matchingReceipt.requestedPositionMissing":
        "Запрошенной позиции нет в этом сохранённом результате.",
      "matchingReceipt.duplicatePosition":
        "Одна и та же позиция указана несколько раз.",
      "matchingReceipt.positionMissing":
        "Сохранённой позиции больше нет в издании.",
      "matchingReceipt.positionNotIncluded":
        "Позиция исключена из этой публикации.",
      "matchingReceipt.sourceNotChosen":
        "Выберите один связанный файл для этой позиции.",
      "matchingReceipt.sourceOutsideReceipt":
        "Выбранный файл не входит в этот сохранённый результат.",
      "matchingReceipt.sourceUnlinked":
        "Выбранный файл не связан с этой позицией.",
      "matchingReceipt.sourceMissing": "Выбранный файл больше недоступен.",
      "matchingReceipt.sourceUnavailable": "Выбранный файл недоступен.",
      "matchingReceipt.formatUnsupported":
        "Этот формат файла нельзя опубликовать в текущем месте назначения.",
      "matchingReceipt.currentPathMissing":
        "У действующей публикации нет записанного пути; заменить её здесь нельзя.",
      "matchingReceipt.outputPathMissing":
        "Планируемый путь публикации не определён.",
      "matchingReceipt.willCreate": "Будет создана новая публикация.",
      "matchingReceipt.willReplace":
        "Действующая публикация будет заменена аудио более высокого качества.",
      "matchingReceipt.alreadyCurrent":
        "Действующая публикация уже использует этот файл.",
      "matchingReceipt.sameSourceDigest":
        "Выбранный файл совпадает с действующей публикацией по аудиодайджесту.",
      "matchingReceipt.blocked": "Эту позицию нельзя опубликовать.",
      "matchingReceipt.qualityNotBetter":
        "Выбранный файл не строго лучше действующей публикации.",
      "matchingReceipt.qualityUnavailable":
        "Качество аудио нельзя сравнить, поэтому действующая публикация не изменяется.",
      "matchingReceipt.transcodeNotProven":
        "Перекодирование с потерями не доказывает улучшение аудио.",
      "matchingReceipt.apply.previewMismatch":
        "Предпросмотр относится к другому сохранённому результату.",
      "matchingReceipt.apply.receiptMissing":
        "Сохранённый результат сопоставления больше не существует.",
      "matchingReceipt.apply.receiptChanged":
        "Сохранённый результат сопоставления изменился после предпросмотра.",
      "matchingReceipt.apply.stateChanged":
        "Предпросмотр устарел; подготовьте его заново.",
      "matchingReceipt.apply.blocked": "Позицию не удалось опубликовать.",
    } satisfies Record<MatchingReceiptPublicationNotice, string>,
  },
} as const;

type ReceiptPublicationText = (typeof copy)[Locale];

function dispositionFor(
  row: MatchingReceiptPublicationRow,
): AggregateDisposition {
  if (row.blockers.includes("matchingReceipt.positionNotIncluded"))
    return "skipped";
  if (row.action === "create") return "create";
  if (row.action === "replace") return "update";
  if (row.action === "unchanged") return "unchanged";
  if (row.blockers.includes("matchingReceipt.formatUnsupported"))
    return "unprocessable";
  return "blocked";
}

export function receiptPublicationNotice(
  locale: Locale,
  notice: MatchingReceiptPublicationNotice,
) {
  return copy[locale].notices[notice];
}

function detailsFor(
  row: MatchingReceiptPublicationRow,
  files: IncomingFiles,
  text: ReceiptPublicationText,
) {
  const file = row.sourceId ? files[row.sourceId] : undefined;
  if (row.target) {
    return individualPublicationDetails({
      current: row.current,
      tags: row.target.tags,
      path: row.target.path,
      renderedPath: row.target.path,
      source: file ? { codec: file.codec, path: file.path } : undefined,
      coverHash: row.target.coverHash,
      lyrics: row.target.lyrics,
    });
  }
  const current = row.current;
  const blocker = text.notices[row.blockers[0] ?? row.reason];
  return {
    error: "",
    loading: false,
    admittedOperationID: "",
    admissionUncertain: false,
    inspection: {
      workflow: current ? ("comparison" as const) : ("first" as const),
      sourceCandidates: [],
      selectedChoice: null,
      needsExplicitChoice: false,
      sourceChoiceDisabled: true,
      preview: {
        blockers: [blocker],
        current_comparison: current
          ? {
              current_components: [current.path],
              rendered_components: [current.path],
              resolved_components: [current.path],
              audio_status: "",
              cover_status: "matches",
            }
          : undefined,
        desired_tags: current?.tags ?? {},
        resolved_path: current?.path,
        selected_source: file
          ? { codec: file.codec, path: file.path }
          : undefined,
        showAudioComparisonBasis: false,
      },
    },
  };
}

export function projectReceiptPublicationRow(
  row: MatchingReceiptPublicationRow,
  files: IncomingFiles,
  locale: Locale,
): ReceiptPublicationRow {
  const text = copy[locale];
  return {
    trackId: row.trackId,
    label: `${row.displayedNumber ?? row.position} · ${row.title}`,
    sourceId: row.sourceId,
    disposition: dispositionFor(row),
    diagnostic:
      text.notices[
        row.action === "blocked" ? (row.blockers[0] ?? row.reason) : row.reason
      ],
    details: detailsFor(row, files, text),
  };
}
