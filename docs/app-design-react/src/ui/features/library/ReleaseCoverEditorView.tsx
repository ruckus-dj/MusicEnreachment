import { useEffect, useEffectEvent, useId, useRef, useState } from "react";
import { AppIcon } from "../../components/AppIcon";
import type { Locale } from "../../i18n/types";
import {
  type DeliveryFailureCause,
  formatRecordedFailure,
} from "../operations/deliveryDiagnostic";
import {
  releaseControlAlertClass,
  releaseControlButtonClass,
} from "./libraryReleaseControlStyles";
import { releaseCoverEditorCopy } from "./releaseCoverEditorCopy";
import { useCoverFileURL } from "./useCoverFileURL";

export type ReleaseCoverEditorImage = {
  imageSrc?: string;
  /** Browser File whose bytes this view previews through an owned object URL. */
  file?: File;
  checksum?: string;
};

export type ReleaseCoverCandidateChoice = {
  id: string;
  front: boolean;
  back: boolean;
  types: readonly string[];
  comment: string;
  thumbnailSrc: string;
};

export type ReleaseCoverCandidatesModel = {
  status: "idle" | "loading" | "pending" | "loaded" | "error";
  items: readonly ReleaseCoverCandidateChoice[];
  error?: string;
  selectingId?: string;
  /** Candidate staged as the pending cover, when known. */
  stagedId?: string;
  disabled?: boolean;
  gallery?: ReleaseCoverGalleryModel;
  editionKey?: string;
  onReveal: () => void;
  onRetry: () => void;
  onSelect: (id: string) => void;
};

type ReleaseCoverGalleryModel = {
  status: "loading" | "unlisted" | "empty" | "pending" | "partial" | "complete";
  missing: readonly {
    id: string;
    number: number;
    status: "pending" | "exhausted";
    savedBytes: number;
    totalBytes?: number;
    reason?: string;
    requestCount?: number;
    maxRequests?: number;
    lastFailure?: Pick<
      DeliveryFailureCause,
      "reason" | "stage" | "httpStatus" | "durationMs" | "durationBasis"
    >;
  }[];
  readFailed?: boolean;
  retryStatus?: "submitting" | "accepted" | "unchanged" | "error";
  retryBusy?: boolean;
  acceptedCount?: number;
  onRetryMissing?: () => void;
};

export type ReleaseCoverEditorViewProps = {
  locale: Locale;
  /** Exact release the cover belongs to, for the dialog description. */
  releaseTitle?: string;
  releaseId: string;
  selected?: ReleaseCoverEditorImage;
  pending?: ReleaseCoverEditorImage;
  busy: boolean;
  applyDisabled: boolean;
  retryDisabled: boolean;
  /** Stages the chosen browser File as the host-owned immutable draft. */
  stageUpload: (file: File) => void;
  onApply: () => void;
  onRetry: () => void;
  /** Closing the dialog; never mutates the current cover. */
  onCancel?: () => void;
  candidates?: ReleaseCoverCandidatesModel;
  warning?: string;
  notice?: string;
  error?: string;
};

type CoverEditorCopy = (typeof releaseCoverEditorCopy)[Locale];

const candidateTypeCopyKeys: Record<string, keyof CoverEditorCopy> = {
  front: "candidateFront",
  back: "candidateBack",
  booklet: "candidateBooklet",
  medium: "candidateMedium",
  tray: "candidateTray",
  spine: "candidateSpine",
  sticker: "candidateSticker",
  poster: "candidatePoster",
  other: "candidateOther",
};

const secondaryButtonClass =
  "min-h-9 cursor-pointer rounded-[var(--control-radius)] border border-[var(--line)] bg-[var(--surface)] px-3 text-sm font-medium text-[var(--ink)] hover:border-[var(--control)] hover:bg-[var(--raised)] focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:outline-offset-2 pointer-coarse:min-h-10";
const primaryButtonClass =
  "min-h-9 cursor-pointer rounded-[var(--control-radius)] border border-transparent bg-[var(--button)] px-3 text-sm font-medium text-[var(--button-text)] hover:bg-[var(--button-hover)] focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:outline-offset-2 pointer-coarse:min-h-10 disabled:cursor-not-allowed disabled:border-[var(--line)] disabled:bg-[var(--raised)] disabled:text-[var(--muted)]";
const galleryButtonClass = `${secondaryButtonClass} justify-self-start disabled:cursor-not-allowed disabled:border-[var(--line)] disabled:bg-[var(--raised)] disabled:text-[var(--muted)]`;

function candidateTypeLabel(type: string, text: CoverEditorCopy): string {
  const key = candidateTypeCopyKeys[type.trim().toLocaleLowerCase()];
  return key ? text[key] : type.trim();
}

function candidateChips(
  candidate: ReleaseCoverCandidateChoice,
  text: CoverEditorCopy,
): string[] {
  const chips: string[] = [];
  const add = (label: string) => {
    const value = label.trim();
    if (!value) return;
    const normalized = value.toLocaleLowerCase();
    if (chips.some((chip) => chip.toLocaleLowerCase() === normalized)) return;
    chips.push(value);
  };
  if (candidate.front) add(text.candidateFront);
  if (candidate.back) add(text.candidateBack);
  for (const type of candidate.types) add(candidateTypeLabel(type, text));
  return chips;
}

function candidateLabel(
  candidate: ReleaseCoverCandidateChoice,
  text: CoverEditorCopy,
): string {
  const details = [...candidateChips(candidate, text), candidate.comment.trim()]
    .filter(Boolean)
    .join(", ");
  return details
    ? `${text.candidateSelect}: ${details}`
    : `${text.candidateSelect}: ${text.candidateArtwork}`;
}

function CoverCandidateList({
  candidates,
  locale,
}: {
  candidates: ReleaseCoverCandidatesModel;
  locale: Locale;
}) {
  const text = releaseCoverEditorCopy[locale];
  if (candidates.status === "idle" || candidates.status === "loading")
    return <p role="status">{text.candidatesLoading}</p>;
  if (candidates.status === "pending") {
    if (
      !candidates.gallery?.readFailed &&
      (candidates.gallery?.status === "empty" ||
        (candidates.gallery?.status === "partial" &&
          candidates.gallery.missing.every(
            (item) => item.status === "exhausted",
          )))
    )
      return null;
    return (
      <div className="grid justify-items-start gap-2">
        <p role="status">{text.candidatesPending}</p>
        <button
          type="button"
          className={releaseControlButtonClass}
          onClick={candidates.onRetry}
        >
          {text.candidatesRetry}
        </button>
      </div>
    );
  }
  if (candidates.status === "error")
    return (
      <div className="grid justify-items-start gap-2">
        <p role="alert" className={releaseControlAlertClass}>
          {candidates.error}
        </p>
        <button
          type="button"
          className={releaseControlButtonClass}
          onClick={candidates.onRetry}
        >
          {text.candidatesRetry}
        </button>
      </div>
    );
  if (!candidates.items.length)
    return candidates.gallery ? null : (
      <p className="text-[var(--muted)]">{text.candidatesEmpty}</p>
    );
  return (
    <ul
      className="m-0 grid list-none grid-cols-[repeat(auto-fill,minmax(min(100%,220px),1fr))] gap-3 p-0"
      aria-busy={candidates.selectingId !== undefined || undefined}
    >
      {candidates.items.map((candidate) => {
        const chips = candidateChips(candidate, text);
        const selecting = candidates.selectingId === candidate.id;
        const staged = candidates.stagedId === candidate.id;
        return (
          <li key={candidate.id} className="min-w-0">
            <button
              type="button"
              className="flex min-h-9 w-full min-w-0 items-start gap-3 rounded-lg border border-[var(--line)] bg-[var(--surface)] p-2 text-left text-[var(--ink)] hover:enabled:border-[var(--control)] hover:enabled:bg-[var(--raised)] disabled:cursor-default disabled:opacity-60 focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:outline-offset-2 data-[staged]:border-[var(--accent)] data-[staged]:bg-[var(--accent-soft)]"
              aria-label={candidateLabel(candidate, text)}
              aria-pressed={staged}
              aria-busy={selecting || undefined}
              data-staged={staged ? "" : undefined}
              disabled={Boolean(candidates.disabled || candidates.selectingId)}
              onClick={() => candidates.onSelect(candidate.id)}
            >
              <img
                className="size-20 flex-none rounded-md border border-[var(--line)] bg-[var(--raised)] object-contain"
                src={candidate.thumbnailSrc}
                alt=""
                loading="lazy"
                decoding="async"
                referrerPolicy="no-referrer"
              />
              <span className="grid min-w-0 gap-1.5">
                <span className="flex flex-wrap gap-1">
                  {chips.length ? (
                    chips.map((chip) => (
                      <span
                        key={chip}
                        className="inline-flex min-h-6 items-center rounded-full border border-[var(--line)] bg-[var(--raised)] px-2 py-0.5 text-xs text-[var(--muted)]"
                      >
                        {chip}
                      </span>
                    ))
                  ) : (
                    <span className="inline-flex min-h-6 items-center rounded-full border border-[var(--line)] bg-[var(--raised)] px-2 py-0.5 text-xs text-[var(--muted)]">
                      {text.candidateArtwork}
                    </span>
                  )}
                </span>
                {candidate.comment.trim() && (
                  <span className="text-sm [overflow-wrap:anywhere]">
                    {candidate.comment.trim()}
                  </span>
                )}
                {selecting && (
                  <span className="text-xs text-[var(--muted)]">
                    {text.candidateSelecting}
                  </span>
                )}
                {staged && !selecting && (
                  <span className="inline-flex items-center gap-1 text-xs font-medium text-[var(--accent-strong)]">
                    <AppIcon name="check" className="size-3.5" />
                    {text.candidateSelected}
                  </span>
                )}
              </span>
            </button>
          </li>
        );
      })}
    </ul>
  );
}

function CoverGalleryStatus({
  gallery,
  locale,
  onRefresh,
}: {
  gallery: ReleaseCoverGalleryModel;
  locale: Locale;
  onRefresh?: () => void;
}) {
  const text = releaseCoverEditorCopy[locale];
  const statusRef = useRef<HTMLParagraphElement>(null);
  const number = new Intl.NumberFormat(locale);
  const bytes = new Intl.NumberFormat(locale, {
    style: "unit",
    unit: "byte",
    unitDisplay: "long",
  });
  const status = {
    loading: gallery.readFailed ? "" : text.galleryLoading,
    unlisted: text.galleryUnlisted,
    empty: text.candidatesEmpty,
    pending: text.galleryIncomplete,
    partial: text.galleryIncomplete,
    complete: "",
  }[gallery.status];
  const feedback = gallery.retryStatus;
  const retryMessage = {
    submitting: text.galleryRetryPending,
    accepted: text.galleryRetryAccepted.replace(
      "{count}",
      number.format(gallery.acceptedCount ?? 0),
    ),
    unchanged: text.galleryRetryUnchanged,
    error: "",
  }[feedback ?? "error"];
  return (
    <>
      <p
        ref={statusRef}
        role="status"
        tabIndex={-1}
        className="m-0 text-sm text-[var(--muted)] empty:sr-only focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent)]"
      >
        {retryMessage || status}
      </p>
      {retryMessage && status && status !== text.galleryLoading ? (
        <p className="m-0 text-sm text-[var(--muted)]">{status}</p>
      ) : null}
      {gallery.readFailed ? (
        <p role="alert" className={`m-0 text-sm ${releaseControlAlertClass}`}>
          {gallery.status === "loading"
            ? text.galleryReadFailed
            : text.galleryReadStale}
        </p>
      ) : null}
      {feedback === "error" ? (
        <p role="alert" className={`m-0 text-sm ${releaseControlAlertClass}`}>
          {text.galleryRetryFailed}
        </p>
      ) : null}
      {gallery.missing.length ? (
        <ul className="m-0 grid list-none gap-2 p-0 text-sm">
          {gallery.missing.map((item) => {
            const reason =
              item.reason === "request_limit"
                ? text.galleryRequestLimit
                : item.reason === "no_progress_limit"
                  ? text.galleryNoProgress
                  : item.reason === "claim_expired"
                    ? text.galleryClaimExpired
                    : undefined;
            const progress =
              item.totalBytes === undefined
                ? text.gallerySavedBytes.replace(
                    "{saved}",
                    bytes.format(item.savedBytes),
                  )
                : text.galleryTotalBytes
                    .replace("{saved}", number.format(item.savedBytes))
                    .replace("{total}", bytes.format(item.totalBytes));
            const requestCount = knownRequestCount(item.requestCount, 0);
            const maxRequests = knownRequestCount(item.maxRequests);
            const requestProgress =
              requestCount !== undefined && maxRequests !== undefined
                ? text.galleryRequestProgress
                    .replace("{count}", number.format(requestCount))
                    .replace("{max}", number.format(maxRequests))
                : requestCount !== undefined
                  ? text.galleryRequestsMade.replace(
                      "{count}",
                      number.format(requestCount),
                    )
                  : maxRequests !== undefined
                    ? text.galleryMaxRequests.replace(
                        "{max}",
                        number.format(maxRequests),
                      )
                    : undefined;
            const facts = galleryFailureFacts(item.lastFailure, locale);
            return (
              <li key={item.id} className="grid min-w-0 gap-1">
                <p className="m-0 flex flex-wrap gap-x-2">
                  <span className="font-medium">
                    {text.galleryImage.replace(
                      "{number}",
                      number.format(item.number),
                    )}
                  </span>
                  <span className="text-[var(--muted)]">
                    {[
                      item.status === "pending"
                        ? text.galleryPending
                        : undefined,
                      reason ??
                        (item.status === "exhausted"
                          ? text.galleryExhausted
                          : undefined),
                      progress,
                      requestProgress,
                    ]
                      .filter(Boolean)
                      .join(" · ")}
                  </span>
                </p>
                {facts.length ? (
                  <div className="grid min-w-0 gap-1 pl-3">
                    <p className="m-0 font-medium">{text.galleryLastFailure}</p>
                    <dl className="m-0 grid gap-1 tabular-nums">
                      {facts.map(({ label, value }) => (
                        <div key={label} className="flex flex-wrap gap-x-2">
                          <dt className="text-[var(--muted)]">{label}:</dt>
                          <dd className="m-0 min-w-0 wrap-anywhere">{value}</dd>
                        </div>
                      ))}
                    </dl>
                  </div>
                ) : null}
              </li>
            );
          })}
        </ul>
      ) : null}
      {gallery.onRetryMissing ? (
        <button
          type="button"
          className={galleryButtonClass}
          disabled={gallery.retryBusy}
          onClick={() => {
            statusRef.current?.focus({ preventScroll: true });
            gallery.onRetryMissing?.();
          }}
        >
          {text.galleryRetryMissing}
        </button>
      ) : null}
      {onRefresh &&
      (gallery.readFailed ||
        gallery.status === "pending" ||
        (gallery.status === "partial" &&
          gallery.missing.some((item) => item.status === "pending"))) ? (
        <button
          type="button"
          className={galleryButtonClass}
          disabled={gallery.retryBusy}
          onClick={() => {
            statusRef.current?.focus({ preventScroll: true });
            onRefresh();
          }}
        >
          {text.galleryRefresh}
        </button>
      ) : null}
    </>
  );
}

function knownRequestCount(value: number | undefined, minimum = 1) {
  return value !== undefined && Number.isSafeInteger(value) && value >= minimum
    ? value
    : undefined;
}

function galleryFailureFacts(
  failure: ReleaseCoverGalleryModel["missing"][number]["lastFailure"],
  locale: Locale,
) {
  if (!failure) return [];
  const { reason, stage, httpStatus, durationMs, durationBasis } = failure;
  const recorded = formatRecordedFailure(
    {
      reason:
        reason === "http_deadline" ||
        reason === "http_status" ||
        reason === "network_error" ||
        reason === "cancelled" ||
        reason === "invalid_response" ||
        reason === "deadline_exceeded"
          ? reason
          : undefined,
      stage:
        stage === "http_request" || stage === "processing_response"
          ? stage
          : undefined,
      httpStatus:
        typeof httpStatus === "number" &&
        ((httpStatus >= 200 && httpStatus < 300) || httpStatus >= 400)
          ? httpStatus
          : undefined,
      durationMs,
      durationBasis,
    },
    locale,
  );
  const text = releaseCoverEditorCopy[locale];
  const reasonLabel =
    reason === "write_error" ? text.galleryWriteError : recorded.reason;
  return reasonLabel
    ? [
        { label: text.galleryFailureReason, value: reasonLabel },
        ...recorded.facts,
      ]
    : recorded.facts;
}

function CoverPreview({
  heading,
  image,
  alt,
  locale,
  headingId,
}: {
  heading: string;
  image?: { imageSrc?: string; checksum?: string };
  alt: string;
  locale: Locale;
  headingId: string;
}) {
  const text = releaseCoverEditorCopy[locale];
  return (
    <section
      className="grid min-w-0 content-start gap-2"
      aria-labelledby={headingId}
    >
      <h3 id={headingId} className="m-0 text-sm font-semibold">
        {heading}
      </h3>
      {image?.imageSrc ? (
        <>
          <img
            className="aspect-square w-full max-w-40 rounded-lg border border-[var(--line)] bg-[var(--raised)] object-contain sm:max-w-[224px]"
            alt={alt}
            src={image.imageSrc}
            referrerPolicy="no-referrer"
          />
          {image.checksum && (
            <p className="m-0 text-xs text-[var(--muted)] [overflow-wrap:anywhere]">
              {text.checksum}: {image.checksum}
            </p>
          )}
        </>
      ) : (
        <p className="m-0 text-sm text-[var(--muted)]">
          {text.noSelectedCover}
        </p>
      )}
    </section>
  );
}

/**
 * Cover editing surface rendered inside the accessible dialog. The host owns
 * cover authority, candidates and upload actions; this view never mutates the
 * selected cover by itself. `onCancel` only closes the dialog, while Apply is
 * the single explicit commit action.
 */
export function ReleaseCoverEditorView({
  locale,
  releaseTitle,
  releaseId,
  selected,
  pending,
  busy,
  applyDisabled,
  retryDisabled,
  stageUpload,
  onApply,
  onRetry,
  onCancel,
  candidates,
  warning,
  notice,
  error,
}: ReleaseCoverEditorViewProps) {
  const text = releaseCoverEditorCopy[locale];
  const descriptionId = useId();
  const availableHeadingId = useId();
  const revealKey = candidates
    ? (candidates.editionKey ?? releaseId)
    : undefined;
  const reveal = useEffectEvent(() => candidates?.onReveal());
  const fileInput = useRef<HTMLInputElement>(null);
  const [draft, setDraft] = useState<{ releaseId: string; file: File }>();
  const upload = draft?.releaseId === releaseId ? draft.file : undefined;
  const uploadReady =
    upload?.type === "image/png" || upload?.type === "image/jpeg";
  const selectedFile = useCoverFileURL(selected?.file);
  const pendingFile = useCoverFileURL(pending?.file);
  const selectedSrc = selected?.file ? selectedFile : selected?.imageSrc;
  const pendingSrc = pending?.file ? pendingFile : pending?.imageSrc;

  function clearDraft() {
    setDraft(undefined);
    if (fileInput.current) fileInput.current.value = "";
  }

  useEffect(() => {
    if (revealKey !== undefined) reveal();
  }, [revealKey]);

  return (
    <section
      aria-labelledby="release-cover-title"
      aria-describedby={descriptionId}
      className="grid min-w-0 gap-5 p-4 sm:p-6"
    >
      <header className="grid min-w-0 gap-1">
        <h2
          id="release-cover-title"
          className="m-0 text-xl font-semibold tracking-[-.01em] wrap-anywhere"
        >
          {text.title}
        </h2>
        {releaseTitle && (
          <p className="m-0 text-sm font-medium text-[var(--ink)] wrap-anywhere">
            {releaseTitle}
          </p>
        )}
        <p id={descriptionId} className="m-0 text-sm text-[var(--muted)]">
          {text.description}
        </p>
      </header>
      <div className="grid min-w-0 gap-5 lg:grid-cols-[minmax(0,240px)_minmax(0,1fr)]">
        <div
          className={`grid min-w-0 content-start gap-4 ${pendingSrc ? "grid-cols-2 lg:grid-cols-1" : ""}`}
        >
          <CoverPreview
            heading={text.selectedCover}
            headingId={`${releaseId}-selected-cover-heading`}
            image={{ imageSrc: selectedSrc, checksum: selected?.checksum }}
            alt={text.selectedCoverAlt}
            locale={locale}
          />
          {pendingSrc && (
            <CoverPreview
              heading={text.pendingCover}
              headingId={`${releaseId}-pending-cover-heading`}
              image={{ imageSrc: pendingSrc, checksum: pending?.checksum }}
              alt={text.pendingCoverAlt}
              locale={locale}
            />
          )}
        </div>
        <div className="grid min-w-0 content-start gap-5">
          {candidates && (
            <section
              className="grid min-w-0 gap-2"
              aria-labelledby={availableHeadingId}
            >
              <h3 id={availableHeadingId} className="m-0 text-sm font-semibold">
                {text.availableCovers}
              </h3>
              <CoverCandidateList candidates={candidates} locale={locale} />
              {candidates.gallery ? (
                <CoverGalleryStatus
                  gallery={candidates.gallery}
                  locale={locale}
                  onRefresh={
                    candidates.status === "loaded"
                      ? candidates.onRetry
                      : undefined
                  }
                />
              ) : null}
            </section>
          )}
          <section className="grid min-w-0 justify-items-start gap-2 rounded-lg border border-[var(--line)] bg-[var(--surface)] p-3">
            <h3 className="m-0 text-sm font-semibold">{text.ownCover}</h3>
            <label className="grid min-w-0 gap-1 text-sm">
              {text.choosePngJpeg}
              <input
                key={releaseId}
                ref={fileInput}
                type="file"
                className="max-w-full rounded bg-[var(--raised)] text-[var(--ink)] max-[599px]:min-h-10"
                accept="image/png,image/jpeg"
                disabled={busy}
                onChange={(event) => {
                  const file = event.target.files?.[0];
                  setDraft(file ? { releaseId, file } : undefined);
                }}
              />
            </label>
            <button
              type="button"
              className={secondaryButtonClass}
              disabled={busy || !uploadReady}
              onClick={() => {
                if (!upload || !uploadReady || busy) return;
                stageUpload(upload);
                clearDraft();
              }}
            >
              {text.uploadCover}
            </button>
          </section>
        </div>
      </div>
      {warning && (
        <p role="alert" className={releaseControlAlertClass}>
          {warning}
        </p>
      )}
      {notice && <p role="status">{notice}</p>}
      {error && (
        <p role="alert" className={releaseControlAlertClass}>
          {error}
        </p>
      )}
      {!retryDisabled && (
        <button
          type="button"
          className={`${secondaryButtonClass} justify-self-start`}
          onClick={onRetry}
        >
          {text.retrySelectedCover}
        </button>
      )}
      <footer className="sticky bottom-0 z-10 -mx-4 -mb-4 flex flex-wrap items-center justify-end gap-2 border-t border-[var(--line)] bg-[var(--surface)] p-4 sm:-mx-6 sm:-mb-6 sm:px-6">
        <button
          type="button"
          className={secondaryButtonClass}
          disabled={busy}
          onClick={onCancel}
        >
          {text.cancel}
        </button>
        <button
          type="button"
          className={primaryButtonClass}
          disabled={applyDisabled}
          onClick={onApply}
        >
          {text.applyCoverToTracks}
        </button>
      </footer>
    </section>
  );
}
