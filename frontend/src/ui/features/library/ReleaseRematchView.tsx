import { useId, useState } from "react";
import { Dialog, Modal, ModalOverlay } from "react-aria-components";
import { AppButton } from "../../components/AppButton";
import { EditionCard, type EditionInfo } from "../../components/EditionCard";
import { ui } from "../../components/uiStyles";
import type { Locale } from "../../i18n/types";
import { ManualSearchView } from "../matching/ManualSearchView";
import type { ManualSearchViewProps } from "../matching/manualSearchContract";
import { CommandReceipt, type ReceiptState } from "./CommandReceipt";
import {
  type EntityRematchModel,
  EntityRematchView,
} from "./EntityRematchView";
import type { SourceKey } from "./MetadataSource";

export type RecordingKey = {
  namespace: "musicbrainz" | "local" | "library";
  id: string;
  label?: string;
};

type Effect = "unchanged" | "blocked" | "unpublished";
type Assignment = "automatic" | "manual" | null;
const nilUUID = "00000000-0000-0000-0000-000000000000";
const uuid =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;
export type MatchBlocker = {
  position_id: string;
  code: string;
};

function RecordingEntry({ model }: { model?: EntityRematchModel }) {
  return model ? <EntityRematchView {...model} /> : null;
}

export type PairImpact = {
  id: string;
  label: string;
  before: string | null;
  after: string | null;
  assignmentBefore: Assignment;
  assignmentAfter: Assignment;
  album: string | null;
  recording_id: string;
  pin?: string;
  pending: boolean;
  pending_proven: boolean;
  pending_source: SourceKey | null;
  pendingLabel?: string;
  current?: string;
  originUnknown: boolean;
  needsApproval: boolean;
  effects: { tags: Effect; path: Effect; file: Effect };
  recordingBound: boolean;
  weak: boolean;
  currentRecording?: RecordingKey;
  proposedRecording?: RecordingKey;
  comparison: "same" | "different" | "unknown";
  path?: string;
};

export type ReleaseRematchPosition = {
  id: string;
  label: string;
  published?: boolean;
  selectedTargetId?: string;
  canAssignManual?: boolean;
  needsApproval?: boolean;
  choices: readonly { id: string; label: string }[];
};

/** The host owns the loaded candidate, mapping, preview and their invalidation. */
export type ReleaseRematchModel = {
  locale: Locale;
  candidate: string;
  positions: readonly ReleaseRematchPosition[] | null;
  preview: {
    summary: string;
    retryConfirmation?: boolean;
    changes?: string[];
    pairs?: PairImpact[];
    blockers?: MatchBlocker[];
    token?: string;
  } | null;
  editions?: { id: string; edition: EditionInfo }[];
  recording?: (recordingId: string) => EntityRematchModel | undefined;
  directLookupDisabled?: boolean;
  disabledDraftCatalog?: string;
  search?: ManualSearchViewProps & {
    operation?: {
      operation_id: string;
      state: "queued" | "running";
      read: (id: string) => void;
    };
  };
  threshold?: number;
  refresh?: {
    editionId: string;
    mbid: string;
    action: "standard" | "accepted" | "unavailable";
    reason?: string;
    onRefresh?: () => void;
    receipt?: ReceiptState;
    operation?: {
      lookupOperationId?: string;
      requestId: string;
      operationId: string;
      result?:
        | "pending"
        | "failed"
        | "stale"
        | "incomplete"
        | "preview_required";
      read?: (requestId: string) => void;
    };
    pending?: boolean;
    refreshed?: boolean;
    retry?: boolean;
  };
  receipt?: ReceiptState;
  onCancel?: () => void;
  stale?: boolean;
  manual?: { accepted: boolean; change: (value: boolean) => void };
  busy: boolean;
  progress?: string;
  error?: string;
  onCandidateChange: (value: string) => void;
  onLoad: () => void;
  onSelect: (positionId: string, targetId: string) => void;
  onPreview: () => void;
  onConfirm: () => void;
  onDismiss: () => void;
};

function hasRecordingProof({
  comparison,
  currentRecording,
  proposedRecording,
}: PairImpact) {
  if (comparison === "unknown") return true;
  if (comparison !== "same" && comparison !== "different") return false;
  if (
    !currentRecording ||
    !proposedRecording ||
    currentRecording.namespace !== proposedRecording.namespace
  )
    return false;
  const { namespace, id: before } = currentRecording;
  const after = proposedRecording.id;
  if (
    typeof before !== "string" ||
    typeof after !== "string" ||
    !before.trim() ||
    !after.trim()
  )
    return false;
  if (namespace === "local")
    return (before === after) === (comparison === "same");
  if (namespace !== "musicbrainz") return false;
  // The host resolves aliases. MBIDs are UUIDs, Local IDs are opaque.
  return (
    uuid.test(before) &&
    uuid.test(after) &&
    (comparison === "same"
      ? before === after
      : before.toLowerCase() !== after.toLowerCase())
  );
}

function validAssignment(pair: string | null, assignment: Assignment) {
  return pair === null
    ? assignment === null
    : !!pair && (assignment === "automatic" || assignment === "manual");
}

/** Catalogue responses must cover the exact requested positions and targets. */
function hasMatchProof({ positions, preview }: ReleaseRematchModel) {
  const rows = preview?.pairs;
  const blockers = preview?.blockers;
  if (
    typeof preview?.token !== "string" ||
    !/^[0-9a-f]{64}$/.test(preview.token) ||
    !Array.isArray(blockers) ||
    !positions?.length ||
    !Array.isArray(rows) ||
    rows.length !== positions.length ||
    rows.some((row) => !row?.id) ||
    new Set(positions.map((position) => position.id)).size !== positions.length
  )
    return false;
  const byId = new Map(rows.map((row) => [row.id, row]));
  if (
    blockers.some(
      (item) =>
        typeof item?.code !== "string" ||
        !item.code.trim() ||
        (item.position_id !== nilUUID && !byId.has(item.position_id)),
    )
  )
    return false;
  return (
    byId.size === positions.length &&
    positions.every((position) => {
      const row = byId.get(position.id);
      const hasBlocker = blockers.some(
        (item) => item.position_id === position.id,
      );
      const blocked = row?.effects?.tags === "blocked";
      if (
        !row?.label ||
        (row.recording_id !== nilUUID && !uuid.test(row.recording_id)) ||
        (row.album === null
          ? !row.pin && position.published !== false
          : !row.album) ||
        typeof row.pending !== "boolean" ||
        typeof row.pending_proven !== "boolean" ||
        (row.pending
          ? !blocked &&
            (!row.pending_proven ||
              !row.pending_source?.provider?.trim() ||
              !uuid.test(row.pending_source.provider_release_id) ||
              !uuid.test(row.pending_source.provider_track_id))
          : row.pending_source !== null) ||
        (row.after === null
          ? !hasBlocker
          : !row.after || row.after !== position.selectedTargetId) ||
        !validAssignment(row.before, row.assignmentBefore) ||
        !validAssignment(row.after, row.assignmentAfter) ||
        (row.assignmentAfter === "automatic" &&
          (row.assignmentBefore !== "automatic" || row.before !== row.after)) ||
        typeof row.weak !== "boolean" ||
        !hasRecordingProof(row) ||
        typeof row.recordingBound !== "boolean" ||
        typeof row.originUnknown !== "boolean" ||
        typeof row.needsApproval !== "boolean" ||
        !row.effects ||
        (position.needsApproval && !row.needsApproval)
      )
        return false;
      const { tags, path, file } = row.effects;
      if (tags !== path || tags !== file) return false;
      if (tags === "unpublished")
        return (
          !row.path &&
          !row.current &&
          !row.originUnknown &&
          position.published !== true
        );
      if (blocked ? !hasBlocker : tags !== "unchanged") return false;
      if (
        position.published === false &&
        (row.path || row.current || row.originUnknown)
      )
        return false;
      return (
        blocked ||
        (position.published !== false && (!!row.current || row.originUnknown))
      );
    })
  );
}

const copy = {
  en: {
    title: "Rematch release",
    intro:
      "Choose an exact MusicBrainz release and match every retained local position to a compatible position on it.",
    candidate: "MusicBrainz release MBID or URL",
    load: "Load release",
    loading: "Working…",
    positions: "Match local positions",
    select: "Choose a target position",
    none: "No compatible positions",
    empty: "There are no retained positions to match.",
    preview: "Preview replacement",
    confirm: "Confirm replacement",
    retry: "Retry confirmation",
    uncertain:
      "The result is unknown. Retry to send the same confirmation again.",
    safety:
      "Local files, CURRENT and your overrides stay in place. The MusicBrainz release link and selected position links will be replaced.",
    cancel: "Cancel",
  },
  ru: {
    title: "Перепривязать издание",
    intro:
      "Выберите точное издание MusicBrainz и сопоставьте каждую сохранённую локальную позицию с совместимой позицией в нём.",
    candidate: "MBID или ссылка на издание MusicBrainz",
    load: "Загрузить издание",
    loading: "Выполняется…",
    positions: "Сопоставление локальных позиций",
    select: "Выберите позицию",
    none: "Нет совместимых позиций",
    empty: "Нет сохранённых позиций для сопоставления.",
    preview: "Предпросмотр замены",
    confirm: "Подтвердить замену",
    retry: "Повторить подтверждение",
    uncertain:
      "Результат неизвестен. При повторе отправим то же подтверждение.",
    safety:
      "Локальные файлы, CURRENT и ваши переопределения сохранятся. Связь с изданием MusicBrainz и выбранные связи позиций будут заменены.",
    cancel: "Отмена",
  },
} as const;

export function ReleaseRematchView(model: ReleaseRematchModel) {
  const [open, setOpen] = useState(false);
  const candidateId = useId();
  const text = copy[model.locale];
  const ru = model.locale === "ru";
  const assignment = (value: Assignment, before: boolean) => {
    if (value === null)
      return before
        ? ru
          ? "Нет пары"
          : "No pair"
        : ru
          ? "не подтверждено"
          : "unverified";
    const name =
      value === "manual"
        ? ru
          ? "Ручное"
          : "Manual"
        : ru
          ? "Автоматическое"
          : "Automatic";
    return before ? name : name.toLowerCase();
  };
  const edition = model.editions?.find((item) => item.id === model.candidate);
  const refresh = model.refresh;
  const sent = refresh?.pending || refresh?.receipt?.status === "unknown";
  const targets =
    model.positions?.map((row) => row.selectedTargetId).filter(Boolean) ?? [];
  const duplicate = new Set(targets).size !== targets.length;
  const complete =
    !!model.positions?.length &&
    !duplicate &&
    !refresh &&
    !model.stale &&
    !model.error &&
    model.positions.every(
      (position) =>
        (model.editions || !position.needsApproval) &&
        position.selectedTargetId &&
        position.choices.some(
          (choice) => choice.id === position.selectedTargetId,
        ),
    );
  const retry = !model.editions && !!model.preview?.retryConfirmation;
  const proof = model.preview?.pairs;
  const missingProof =
    !!model.editions && !!model.preview && !hasMatchProof(model);
  const causes = Array.isArray(model.preview?.blockers)
    ? model.preview.blockers
    : [];
  const blocked =
    !complete ||
    missingProof ||
    !!causes.length ||
    !!proof?.some(
      (pair) =>
        pair.needsApproval ||
        Object.values(pair.effects ?? {}).includes("blocked"),
    );
  const reasons: Record<string, string> = ru
    ? {
        edition_unverified: "Издание не подтверждено.",
        edition_owned: "Издание принадлежит другому альбому.",
        edition_retained:
          "Текущее издание используется источником альбома или трека. Можно изменить пары этого издания или выбрать другой каталог.",
        catalog_disabled: "Каталог отключён.",
        missing_graph_revision: "Не удалось проверить версию связей альбома.",
        unknown_position: "Позиция не найдена в альбоме.",
        duplicate_track: "Трек издания назначен дважды.",
        incomplete_coverage: "Не все позиции сопоставлены.",
        track_unavailable: "Трек издания недоступен.",
        explicit_required: "Назначьте пару вручную.",
        shared_local_track: "Трек Local используется совместно.",
        foreign_binding: "Связь принадлежит другой позиции.",
        missing_proof: "Не подтверждена сохранность источника или CURRENT.",
        publication_in_progress: "Публикация ещё не завершена.",
        pending_unverified:
          "Не удалось проверить ожидающую установку источника.",
      }
    : {
        edition_unverified: "The edition could not be verified.",
        edition_owned: "The edition belongs to another album.",
        edition_retained:
          "The current edition supplies album or track metadata. Remap its positions or choose another catalogue.",
        catalog_disabled: "The catalogue is disabled.",
        missing_graph_revision:
          "The album binding revision could not be verified.",
        unknown_position: "Position not found in this album.",
        duplicate_track: "Edition track assigned twice.",
        incomplete_coverage: "Some positions are unmatched.",
        track_unavailable: "Edition track unavailable.",
        explicit_required: "Assign this pair manually.",
        shared_local_track: "This Local track is shared.",
        foreign_binding: "The binding belongs to another position.",
        missing_proof: "Cannot verify preservation of the source or CURRENT.",
        publication_in_progress: "Publication is still in progress.",
        pending_unverified:
          "The pending source installation could not be verified.",
      };
  const reason = (code: string) =>
    Object.hasOwn(reasons, code)
      ? reasons[code]
      : ru
        ? "Сопоставление заблокировано. Подробности недоступны."
        : "Matching is blocked. Details are unavailable.";
  const effects = ru
    ? {
        unchanged: "без изменений",
        blocked: "заблокировано",
        unpublished: "не опубликовано",
      }
    : {
        unchanged: "unchanged",
        blocked: "blocked",
        unpublished: "unpublished",
      };
  const dismiss = () => {
    if (model.busy) return;
    setOpen(false);
    model.onDismiss();
  };
  return (
    <>
      <AppButton
        isDisabled={model.receipt?.status === "unknown"}
        onPress={() => setOpen(true)}
      >
        {text.title}
      </AppButton>
      <CommandReceipt
        receipt={model.receipt}
        locale={model.locale}
        showRequestId={!!model.editions}
      />
      <ModalOverlay
        isOpen={open}
        onOpenChange={(next) => {
          if (!next) dismiss();
        }}
        isDismissable={!model.busy}
        isKeyboardDismissDisabled={model.busy}
        className="fixed inset-0 z-50 grid place-items-start justify-center overflow-y-auto bg-[rgb(0_0_0/0.5)] p-3 sm:place-items-center sm:p-6"
      >
        <Modal className="max-h-[min(88dvh,900px)] w-full max-w-2xl overflow-y-auto rounded-[var(--radius)] border border-[var(--line)] bg-[var(--surface)] p-5 text-[var(--ink)] shadow-[0_24px_64px_rgb(0_0_0/0.26)]">
          <Dialog
            aria-label={text.title}
            className="grid min-w-0 gap-4 outline-none"
          >
            <header>
              <h2 className="m-0 text-lg font-semibold">{text.title}</h2>
              <p className="mt-2 text-sm">
                {model.editions
                  ? ru
                    ? "Выберите издание каталога. Сопоставьте все позиции без повторов. Слабые пары можно назначить вручную."
                    : "Choose a catalogue edition. Match every position once. You can assign weak pairs manually."
                  : text.intro}
              </p>
            </header>
            <div className="grid gap-2">
              {model.search && !sent && (
                <details>
                  <summary>
                    {ru
                      ? "Найти другое издание или указать MBID / URL"
                      : "Find another edition or enter MBID / URL"}
                  </summary>
                  <ManualSearchView {...model.search} />
                  {model.search.operation && (
                    <AppButton
                      onPress={() => {
                        const op = model.search?.operation;
                        if (op) op.read(op.operation_id);
                      }}
                    >
                      {model.search.operation.state === "queued"
                        ? ru
                          ? "В очереди · Проверить статус"
                          : "Queued · Check status"
                        : ru
                          ? "Выполняется · Прочитать результат"
                          : "Running · Read result"}
                    </AppButton>
                  )}
                </details>
              )}
              {model.editions ? (
                <>
                  <label className="grid min-w-0 gap-1">
                    {ru ? "Издание каталога" : "Catalogue edition"}
                    <select
                      className={ui.input}
                      value={model.candidate}
                      disabled={model.busy || sent}
                      onChange={(event) =>
                        model.onCandidateChange(event.target.value)
                      }
                    >
                      <option value="">
                        {ru ? "Выберите издание" : "Choose an edition"}
                      </option>
                      {model.editions.map(({ id, edition: item }) => (
                        <option key={id} value={id}>
                          {[item.provider, item.title, item.year, item.catalog]
                            .filter(Boolean)
                            .join(" · ")}
                        </option>
                      ))}
                    </select>
                  </label>
                  {edition && (
                    <EditionCard
                      edition={edition.edition}
                      locale={model.locale}
                    />
                  )}
                  <p className={ui.fieldHelp}>
                    {ru ? "Порог пары" : "Pair threshold"} · {model.threshold}%
                  </p>
                </>
              ) : (
                <>
                  <label htmlFor={candidateId} className="font-medium">
                    {text.candidate}
                  </label>
                  <input
                    id={candidateId}
                    className="min-h-10 w-full rounded border border-[var(--line)] bg-[var(--surface)] px-3"
                    value={model.candidate}
                    disabled={model.busy || model.directLookupDisabled}
                    onChange={(event) =>
                      model.onCandidateChange(event.target.value)
                    }
                  />
                </>
              )}
              <div>
                <AppButton
                  isDisabled={
                    model.busy ||
                    retry ||
                    (!!refresh && !refresh.refreshed && !refresh.retry) ||
                    !!model.disabledDraftCatalog ||
                    model.directLookupDisabled ||
                    !model.candidate.trim() ||
                    (!!model.editions && (!edition || !!model.error))
                  }
                  onPress={model.onLoad}
                >
                  {refresh?.refreshed
                    ? ru
                      ? "Загрузить издание заново"
                      : "Reload edition"
                    : model.stale
                      ? ru
                        ? "Обновить расстановку"
                        : "Refresh mapping"
                      : text.load}
                </AppButton>
              </div>
            </div>
            {refresh && (
              <section className="grid gap-2" aria-live="polite">
                <p className="wrap-anywhere">
                  {refresh.editionId} · MBID {refresh.mbid}
                </p>
                {refresh.reason ? (
                  <p role="alert">{refresh.reason}</p>
                ) : refresh.refreshed ? (
                  <p>
                    {ru
                      ? "Данные обновлены. Загрузите издание заново и проверьте новый предпросмотр. Публикации обновляются отдельно."
                      : "Data refreshed. Reload the edition and review a new preview. Publication refresh runs separately."}
                  </p>
                ) : refresh.operation?.result === "pending" ? (
                  <p>
                    {ru
                      ? "Обновление ещё выполняется. Повторите чтение результата."
                      : "Refresh is still running. Read the result again."}
                  </p>
                ) : sent ? (
                  <p>
                    {ru
                      ? "Обновление отправлено. Закрытие его не отменяет."
                      : "Refresh submitted. Closing does not cancel it."}
                  </p>
                ) : (
                  <>
                    {refresh.action !== "unavailable" && (
                      <p>
                        {refresh.action === "standard"
                          ? ru
                            ? "Обновление связанного издания MusicBrainz"
                            : "Refresh the linked MusicBrainz edition"
                          : ru
                            ? "Обновление по принятой карте этого альбома"
                            : "Refresh using this album’s accepted mapping"}
                      </p>
                    )}
                    <p role="alert">
                      {ru
                        ? "Данные издания устарели. Обновление может вызвать повторную публикацию затронутых треков. После обновления проверьте сопоставление заново."
                        : "Edition data is out of date. Refreshing it may republish affected tracks. Review the mapping again after the refresh."}
                    </p>
                    {refresh.action !== "unavailable" && refresh.onRefresh && (
                      <AppButton
                        isDisabled={model.busy}
                        onPress={refresh.onRefresh}
                      >
                        {ru
                          ? "Обновить данные издания"
                          : "Refresh edition data"}
                      </AppButton>
                    )}
                  </>
                )}
                {refresh.operation ? (
                  <>
                    <p className="wrap-anywhere">
                      {ru ? "ID операции" : "Operation ID"} ·{" "}
                      {refresh.operation.operationId}
                      {refresh.operation.lookupOperationId && (
                        <>
                          <br />
                          {ru ? "ID загрузки издания" : "Edition lookup ID"} ·{" "}
                          {refresh.operation.lookupOperationId}
                        </>
                      )}
                      <br />
                      {ru ? "ID запроса" : "Request ID"} ·{" "}
                      {refresh.operation.requestId}
                    </p>
                    {refresh.operation.read && (
                      <AppButton
                        onPress={() =>
                          refresh.operation?.read?.(refresh.operation.requestId)
                        }
                      >
                        {ru
                          ? "Прочитать результат обновления"
                          : "Read refresh result"}
                      </AppButton>
                    )}
                  </>
                ) : (
                  <CommandReceipt
                    receipt={refresh.receipt}
                    locale={model.locale}
                    showRequestId
                  />
                )}
              </section>
            )}
            {model.busy && (
              <p role="status">{model.progress || text.loading}</p>
            )}
            {model.error && (
              <p role="alert" className="text-[var(--error)] wrap-anywhere">
                {model.error}
              </p>
            )}
            {model.receipt?.status === "rejected" &&
              model.receipt.reason === "busy" && (
                <CommandReceipt receipt={model.receipt} locale={model.locale} />
              )}
            {model.disabledDraftCatalog ? (
              <p role="alert">
                {ru
                  ? `Каталог ${model.disabledDraftCatalog} отключён. Включите его, чтобы обновить расстановку. Черновик сохранён.`
                  : `${model.disabledDraftCatalog} is disabled. Enable it to refresh the mapping. Your draft is preserved.`}
              </p>
            ) : model.stale && !refresh ? (
              <p role="alert">
                {ru
                  ? "Данные изменились. Обновите и проверьте назначения."
                  : "Data changed. Refresh and review the mapping."}
              </p>
            ) : null}
            {duplicate && (
              <p role="alert">
                {ru ? "Позиция выбрана дважды" : "Duplicate target position"}
              </p>
            )}
            {!refresh && model.positions !== null && (
              <section className="grid gap-3" aria-label={text.positions}>
                <h3 className="m-0 font-semibold">{text.positions}</h3>
                {model.editions && (
                  <p className={ui.fieldHelp}>
                    {ru
                      ? "Снять назначение можно только в черновике. Для подтверждения назначьте каждой позиции отдельный трек."
                      : "Clearing a pair only changes the draft. Assign a distinct track to every position before confirming."}
                  </p>
                )}
                {model.positions.length === 0 && <p>{text.empty}</p>}
                {model.positions.map((position) => (
                  <div key={position.id} className="grid min-w-0 gap-1">
                    <label className="grid min-w-0 gap-1">
                      <span>{position.label}</span>
                      <select
                        className="min-h-10 w-full rounded border border-[var(--line)] bg-[var(--surface)] px-3"
                        value={position.selectedTargetId ?? ""}
                        disabled={
                          model.busy ||
                          model.stale ||
                          position.choices.length === 0
                        }
                        onChange={(event) =>
                          model.onSelect(position.id, event.target.value)
                        }
                      >
                        <option value="">
                          {position.choices.length ? text.select : text.none}
                        </option>
                        {position.choices.map((choice) => (
                          <option key={choice.id} value={choice.id}>
                            {choice.label}
                          </option>
                        ))}
                      </select>
                    </label>
                    {(position.needsApproval || position.canAssignManual) && (
                      <AppButton
                        size="sm"
                        isDisabled={model.busy || model.stale}
                        onPress={() =>
                          model.onSelect(
                            position.id,
                            position.selectedTargetId ?? "",
                          )
                        }
                      >
                        {position.needsApproval
                          ? ru
                            ? "Назначить слабую пару"
                            : "Assign weak pair"
                          : ru
                            ? "Назначить эту пару вручную"
                            : "Assign this pair manually"}
                      </AppButton>
                    )}
                  </div>
                ))}
                <div>
                  <AppButton
                    isDisabled={model.busy || retry || !complete}
                    onPress={model.onPreview}
                  >
                    {text.preview}
                  </AppButton>
                </div>
              </section>
            )}
            {!refresh &&
              model.preview &&
              (complete || (model.editions && causes.length > 0)) && (
                <section className="grid gap-2 border-t border-[var(--line)] pt-4">
                  <h3 className="m-0 font-semibold">{text.preview}</h3>
                  {retry ? (
                    <p role="alert">{text.uncertain}</p>
                  ) : (
                    <p className="wrap-anywhere">{model.preview.summary}</p>
                  )}
                  {causes.map((item) => {
                    if (!item) return null;
                    const album = item.position_id === nilUUID;
                    if (!album && !missingProof) return null;
                    const scope = album
                      ? ru
                        ? "Альбом"
                        : "Album"
                      : (model.positions?.find(
                          (row) => row.id === item.position_id,
                        )?.label ?? (ru ? "Позиция" : "Position"));
                    return (
                      <p role="alert" key={`${item.position_id}/${item.code}`}>
                        {scope} · {reason(item.code)}
                      </p>
                    );
                  })}
                  {missingProof && (
                    <p role="alert">
                      {ru
                        ? "Не все последствия подтверждены. Обновите предпросмотр."
                        : "Some effects are unverified. Refresh the preview."}
                    </p>
                  )}
                  {!missingProof &&
                    model.preview.pairs?.map((pair) => (
                      <div
                        className="grid gap-1 border-t border-[var(--line)] pt-2 wrap-anywhere"
                        key={pair.id}
                      >
                        <strong>{pair.label}</strong>
                        <p>
                          {ru ? "Связь каталога" : "Catalogue pair"} ·{" "}
                          {pair.before ?? "∅"} →{" "}
                          {pair.after ??
                            (ru ? "не подтверждено" : "unverified")}
                        </p>
                        <p>
                          {ru ? "Назначение" : "Assignment"} ·{" "}
                          {assignment(pair.assignmentBefore, true)} →{" "}
                          {assignment(pair.assignmentAfter, false)}
                        </p>
                        {pair.weak && <p>{ru ? "Слабая пара" : "Weak pair"}</p>}
                        {pair.needsApproval && (
                          <p role="alert">
                            {ru
                              ? "Нужно явно назначить эту пару."
                              : "Assign this pair explicitly."}
                          </p>
                        )}
                        <p>
                          {ru ? "Запись" : "Recording"} ·{" "}
                          {pair.currentRecording
                            ? pair.currentRecording.namespace +
                              " · " +
                              pair.currentRecording.id
                            : "?"}{" "}
                          →{" "}
                          {pair.proposedRecording
                            ? pair.proposedRecording.namespace +
                              " · " +
                              pair.proposedRecording.id
                            : "?"}
                        </p>
                        {pair.comparison === "different" ? (
                          <p role="alert" className="text-[var(--warning)]">
                            {ru
                              ? "У пары другая запись. Связь записи в медиатеке не изменится."
                              : "The pair refers to a different recording. The library recording binding stays unchanged."}
                          </p>
                        ) : (
                          <p>
                            {pair.comparison === "same"
                              ? ru
                                ? "Записи совпадают"
                                : "Same recording"
                              : ru
                                ? "Нет сопоставимых связей записи"
                                : "No comparable recording bindings"}
                          </p>
                        )}
                        <p>
                          {blocked
                            ? ru
                              ? "Принятый источник альбома"
                              : "Accepted album source"
                            : ru
                              ? "Принятый источник альбома без изменений"
                              : "Accepted album source unchanged"}{" "}
                          · {pair.album ?? (ru ? "нет пары" : "no pair")}
                        </p>
                        {pair.pin && (
                          <p>
                            {ru ? "Фиксация трека" : "Track pin"} · {pair.pin}
                          </p>
                        )}
                        {pair.pending && (
                          <p>
                            {ru ? "Ожидает установки" : "Pending installation"}{" "}
                            ·{" "}
                            {pair.pendingLabel ??
                              pair.pending_source?.provider_track_id ??
                              "—"}{" "}
                            ·{" "}
                            {pair.pending_proven
                              ? ru
                                ? "подтверждено"
                                : "verified"
                              : ru
                                ? "не подтверждено"
                                : "unverified"}
                          </p>
                        )}
                        {model.recording && pair.recording_id !== nilUUID && (
                          <RecordingEntry
                            model={model.recording(pair.recording_id)}
                          />
                        )}
                        {(pair.current || pair.originUnknown) && (
                          <p>
                            CURRENT{pair.current && ` · ${pair.current}`}
                            {pair.originUnknown &&
                              (ru
                                ? " · происхождение неизвестно"
                                : " · origin unknown")}
                          </p>
                        )}
                        <p>
                          {pair.recordingBound
                            ? ru
                              ? "У принятой пары подтверждена связь записи"
                              : "Accepted pair has a confirmed recording binding"
                            : ru
                              ? "У принятой пары связь записи не подтверждена"
                              : "Accepted pair has no confirmed recording binding"}
                        </p>
                        {pair.effects && (
                          <p>
                            {ru ? "Теги" : "Tags"} ·{" "}
                            {effects[pair.effects.tags]} ·{" "}
                            {ru ? "Путь" : "Path"} ·{" "}
                            {effects[pair.effects.path]} ·{" "}
                            {ru ? "Файл" : "File"} ·{" "}
                            {effects[pair.effects.file]}
                            {pair.path && ` · ${pair.path}`}
                          </p>
                        )}
                        {model.preview?.blockers
                          ?.filter((item) => item.position_id === pair.id)
                          .map(({ code }) => (
                            <p role="alert" key={code}>
                              {reason(code)}
                            </p>
                          ))}
                      </div>
                    ))}
                  {!model.editions &&
                    !model.preview.pairs &&
                    model.preview.changes?.map((change) => (
                      <p key={change} className="wrap-anywhere">
                        {change}
                      </p>
                    ))}
                  <p>
                    {model.editions && blocked
                      ? ru
                        ? "Подтверждение недоступно. Ничего не сохранено."
                        : "Confirmation unavailable. Nothing saved."
                      : model.editions
                        ? ru
                          ? "Меняются только связи каталога. Источник, фиксации, идентичность записи в медиатеке и аудио сохранятся. Новые пары принимаются отдельно в выборе источника. Смена идентичности требует отдельного подтверждения всех затронутых позиций."
                          : "Only catalogue links change. Sources, pins, library recording identity and audio stay unchanged. Accept new pairs separately in source selection. Changing identity requires separate confirmation of every affected position."
                        : text.safety}
                  </p>
                  {model.manual && (
                    <label>
                      <input
                        type="checkbox"
                        checked={model.manual.accepted}
                        disabled={model.busy || blocked}
                        onChange={(event) =>
                          model.manual?.change(event.target.checked)
                        }
                      />{" "}
                      {ru
                        ? "Разрешаю заменить прежние ручные соответствия этого каталога"
                        : "Allow replacing previous manual matches in this catalogue"}
                    </label>
                  )}
                  <div>
                    <AppButton
                      isDisabled={
                        model.busy ||
                        blocked ||
                        (!!model.manual && !model.manual.accepted)
                      }
                      onPress={() => {
                        if (blocked || (model.manual && !model.manual.accepted))
                          return;
                        model.onConfirm();
                        if (model.editions) setOpen(false);
                      }}
                    >
                      {retry ? text.retry : text.confirm}
                    </AppButton>
                  </div>
                </section>
              )}
            <div>
              <AppButton
                isDisabled={model.busy || sent}
                onPress={() => {
                  if (!model.onCancel) return dismiss();
                  model.onCancel();
                  setOpen(false);
                }}
              >
                {text.cancel}
              </AppButton>
              {model.onCancel && (
                <AppButton isDisabled={model.busy} onPress={dismiss}>
                  {ru ? "Закрыть с черновиком" : "Close and keep draft"}
                </AppButton>
              )}
            </div>
          </Dialog>
        </Modal>
      </ModalOverlay>
    </>
  );
}
