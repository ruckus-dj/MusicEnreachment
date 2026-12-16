import { type Ref, useEffect, useMemo, useRef, useState } from "react";
import { Input, Label, TextField } from "react-aria-components";
import { AppBreadcrumbs } from "../../components/AppBreadcrumbs";
import { AppButton } from "../../components/AppButton";
import { focusView } from "../../components/useViewFocus";
import { IncomingTagComparisonView } from "../incoming/IncomingTagComparisonView";
import {
  IncomingTagEncodingReviewOutlet,
  type IncomingTagEncodingReviewSource,
} from "../incoming/IncomingTagEncodingReviewOutlet";
import type { IncomingTagComparisonSource } from "../incoming/incomingTagComparisonModel";
import type { ManualReleasePreparationSource } from "./ManualReleasePreparationOutlet";
import type { ManualSearchSource } from "./ManualSearchOutlet";
import {
  type MatchingAutomaticHistory,
  MatchingAutomaticHistoryView,
} from "./MatchingAutomaticHistoryView";
import { MatchingBoard, type MatchingBoardProps } from "./MatchingBoard";
import type { MatchingBoardSource } from "./MatchingBoardSourceLabel";
import { MatchingEvidenceInspector } from "./MatchingEvidenceInspector";
import { MatchingPreview, type MatchingPreviewRow } from "./MatchingPreview";
import { MatchingReviewSearchView } from "./MatchingReviewSearchView";
import {
  type MatchingSavedReceiptModel,
  MatchingSavedReceiptView,
} from "./MatchingSavedReceiptView";
import { MatchingSourcePathLabel } from "./MatchingSourcePathLabel";
import {
  MatchingSourceDetails,
  type MatchingSourceInspection,
  MatchingSourceList,
} from "./MatchingSourceReview";
import { MatchingSourceSortSelect } from "./MatchingSourceSortSelect";
import {
  MatchingWorkspaceLayout,
  matchingInspectorActions,
  matchingInspectorContent,
  matchingInspectorPanel,
} from "./MatchingWorkspaceLayout";
import {
  matchingBoardClass,
  matchingBoardClasses,
} from "./matchingBoardStyles";
import {
  compareSourceFiles,
  type SourceFileSort,
  sourceOrderKey,
} from "./sourceFileOrder";
import type {
  MatchingWorkspaceCandidate,
  MatchingWorkspaceLocale,
  MatchingWorkspacePosition,
  MatchingWorkspaceSource,
} from "./types";

export type MatchingScreenViewAction = {
  label: string;
  disabled?: boolean;
  onPress: () => void;
};

export type MatchingScreenViewHeading = {
  backHref: string;
  backLabel: string;
  sourceDirectoryLabel?: string;
  sourcePath?: string;
  title: string;
  hint?: string;
  id?: string;
  headingRef?: Ref<HTMLHeadingElement>;
};

type MatchingScreenViewOption = {
  value: string;
  label: string;
};

export type MatchingScreenViewCandidateRow = {
  key: string;
  fileName: string;
  releaseTitle: string;
  evidence: string;
};

export type MatchingScreenViewBoard = MatchingBoardProps;

type MatchingScreenViewRecordingResult = {
  key: string;
  title: string;
  releaseTitle: string;
  duration: string;
  linkLabel: string;
  onLink: () => void;
};

type MatchingScreenViewRecording = {
  title: string;
  queryLabel: string;
  ariaSearchLabel: string;
  query: string;
  onQueryChange: (value: string) => void;
  onSubmit: () => void;
  searchLabel: string;
  closeLabel: string;
  onClose: () => void;
  hint: string;
  results: readonly MatchingScreenViewRecordingResult[];
};

type MatchingScreenViewFooter = {
  assignedLabel: string;
  summary: string;
  previewLabel: string;
  previewDisabled: boolean;
  onPreview: () => void;
};

export type MatchingScreenViewPreviewDetail = {
  key: string;
  title: string;
  text: string;
};

export type MatchingScreenViewPreview = {
  revision?: string;
  heading: string;
  releaseTitle?: string;
  summary: string;
  rows: readonly MatchingPreviewRow[];
  notice?: string;
  primary: MatchingScreenViewAction;
  secondary?: MatchingScreenViewAction;
  details?: {
    heading: string;
    items: readonly MatchingScreenViewPreviewDetail[];
  };
};

type MatchingScreenViewEvidence = {
  fileName?: string;
  position: MatchingWorkspacePosition;
  rawTags?: Record<string, string[] | null>;
  displayTags?: Record<string, string[] | null>;
  candidate?: MatchingWorkspaceCandidate;
};

type MatchingScreenViewInspectorActions = {
  ariaLabel?: string;
  error?: string;
  notice?: string;
  stale?: string;
  buttons: readonly MatchingScreenViewAction[];
};

type MatchingScreenViewInspector = {
  ariaLabel: string;
  title: string;
  context?: string;
  evidence: MatchingScreenViewEvidence | null;
  source?: MatchingSourceInspection;
  emptyText: string;
  actions?: MatchingScreenViewInspectorActions;
};

type MatchingScreenViewEmptyBoard = {
  positions: {
    heading: string;
    loading?: string;
    error?: MatchingScreenViewAction;
    instruction: string;
  };
  sources: {
    heading: string;
    instruction: string;
    members: readonly MatchingWorkspaceSource[];
    emptyText: string;
  };
};

type MatchingScreenViewReview = {
  releaseSelection: {
    heading: string;
    label: string;
    disabled?: boolean;
    value: string;
    placeholder: string;
    options: readonly MatchingScreenViewOption[];
    onChange: (value: string) => void;
    savedText?: string;
  };
  candidates: {
    heading: string;
    rows: readonly MatchingScreenViewCandidateRow[];
  };
};

export type MatchingScreenViewWorkspace = {
  kind: "workspace";
  locale: MatchingWorkspaceLocale;
  hidden?: boolean;
  heading: MatchingScreenViewHeading;
  feedback?: { text: string; visible: boolean };
  summary?: { assigned: string; free: string; detail: string };
  status?: { loading?: string; error?: string };
  groupSelect?: {
    label: string;
    value: string;
    options: readonly MatchingScreenViewOption[];
    onChange: (value: string) => void;
  };
  encoding?: IncomingTagEncodingReviewSource;
  tagComparison?: IncomingTagComparisonSource;
  /** Null means the review was read but has no automatic history. */
  automaticHistory?: MatchingAutomaticHistory | null;
  evaluation?: {
    loading?: string;
    error?: { text: string; retry: MatchingScreenViewAction };
    unavailable?: string;
  };
  authority?: {
    heading: string;
    mode?: string;
    notice?: string;
    returnToAutomatic?: MatchingScreenViewAction;
    refresh?: MatchingScreenViewAction;
  };
  search: ManualSearchSource;
  preparation: ManualReleasePreparationSource;
  createLocalReleaseHref?: string;
  review?: MatchingScreenViewReview;
  board: MatchingScreenViewBoard | null;
  emptyBoard?: MatchingScreenViewEmptyBoard;
  sourceReview?: {
    heading: string;
    emptyText: string;
    sources: readonly MatchingBoardSource[];
    onSelect: (id: string) => void;
    loading?: string;
    retry?: MatchingScreenViewAction;
  };
  inspector: MatchingScreenViewInspector;
  recording?: MatchingScreenViewRecording | null;
  footer?: MatchingScreenViewFooter | null;
  preview?: MatchingScreenViewPreview | null;
  onEscape?: () => void;
};

export type MatchingScreenViewModel =
  | {
      kind: "receipt";
      locale: MatchingWorkspaceLocale;
      hidden?: boolean;
      heading: MatchingScreenViewHeading;
      body: MatchingSavedReceiptModel;
    }
  | {
      kind: "loading";
      locale: MatchingWorkspaceLocale;
      hidden?: boolean;
      heading: MatchingScreenViewHeading;
      message: string;
    }
  | {
      kind: "error";
      locale: MatchingWorkspaceLocale;
      hidden?: boolean;
      heading: MatchingScreenViewHeading;
      message: string;
      retry?: MatchingScreenViewAction;
    }
  | {
      kind: "missing";
      locale: MatchingWorkspaceLocale;
      hidden?: boolean;
      heading: MatchingScreenViewHeading;
      message?: string;
    }
  | MatchingScreenViewWorkspace;

const pageSectionClass =
  "relative mx-auto w-full max-w-[1500px] px-0 text-[var(--ink)]";

const workspaceSectionClass = [
  "relative mx-auto w-full max-w-[1500px] px-0 text-[var(--ink)]",
  "min-[1400px]:flex min-[1400px]:h-full min-[1400px]:min-h-0 min-[1400px]:flex-col",
].join(" ");

const pageTitleClass =
  "m-0 mt-2 text-[26px]/[1.2] font-semibold tracking-[-.02em] [text-wrap:balance]";
const workspaceTitleClass =
  "m-0 mt-2 text-[26px]/[1.2] font-semibold tracking-[-.02em] [text-wrap:balance]";
const sectionHeadingClass = "m-0 mb-3 text-base font-semibold";
const surfacePanel =
  "min-w-0 rounded-xl border border-[var(--line)] bg-[var(--surface)] p-4";
const recordingFieldClass = "min-w-0";
const recordingInputClass =
  "h-9 min-w-0 w-full rounded-lg border border-[var(--line)] bg-[var(--surface)] px-3 text-sm text-[var(--ink)] hover:border-[var(--control)] focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:outline-offset-0";

function ScreenHeader({
  heading,
  workspace,
  compact,
}: {
  heading: MatchingScreenViewHeading;
  workspace: boolean;
  compact: boolean;
}) {
  return (
    <header className={workspace ? "mb-4 min-[1400px]:shrink-0" : undefined}>
      {compact ? (
        <a
          href={heading.backHref}
          className="inline-block rounded-sm text-sm text-[var(--muted)] underline-offset-2 hover:text-[var(--ink)] hover:underline focus-visible:outline-2 focus-visible:outline-[var(--accent)]"
        >
          {heading.backLabel}
        </a>
      ) : (
        <AppBreadcrumbs
          label={heading.backLabel}
          items={[
            {
              id: "back",
              label: heading.backLabel,
              href: heading.backHref,
            },
            ...(workspace && heading.sourceDirectoryLabel && heading.sourcePath
              ? [
                  {
                    id: "source",
                    label: `${heading.sourceDirectoryLabel}: ${heading.sourcePath}`,
                  },
                ]
              : []),
            { id: "current", label: heading.title },
          ]}
        />
      )}
      <h1
        id={heading.id}
        ref={heading.headingRef}
        tabIndex={heading.headingRef || heading.id ? -1 : undefined}
        className={workspace ? workspaceTitleClass : pageTitleClass}
      >
        {heading.title}
      </h1>
      {heading.hint ? (
        <p className="mt-1 text-[var(--muted)]">{heading.hint}</p>
      ) : null}
    </header>
  );
}

function ReviewSelection({ review }: { review: MatchingScreenViewReview }) {
  const { releaseSelection, candidates } = review;
  return (
    <div className="mt-3 space-y-3">
      <h3 className="sr-only">{releaseSelection.heading}</h3>
      <label className="block text-sm font-medium">
        {releaseSelection.label}
        <select
          disabled={releaseSelection.disabled}
          className="mt-1 block w-full rounded border border-[var(--control)] bg-[var(--surface)] p-2"
          value={releaseSelection.value}
          onChange={(event) => releaseSelection.onChange(event.target.value)}
        >
          <option value="">{releaseSelection.placeholder}</option>
          {releaseSelection.options.map((option) => (
            <option key={option.value} value={option.value}>
              {option.label}
            </option>
          ))}
        </select>
      </label>
      {releaseSelection.savedText ? (
        <p className="text-sm">{releaseSelection.savedText}</p>
      ) : null}
      {candidates.rows.length ? (
        <details className="text-sm">
          <summary className="cursor-pointer font-medium">
            {candidates.heading}
          </summary>
          <ul className="mt-2 max-h-[22rem] space-y-2 overflow-y-auto text-sm">
            {candidates.rows.map((row) => (
              <li
                key={row.key}
                className="rounded border border-[var(--line)] p-2"
              >
                <strong>{row.fileName}</strong>
                <p>{row.releaseTitle}</p>
                <p>{row.evidence}</p>
              </li>
            ))}
          </ul>
        </details>
      ) : null}
    </div>
  );
}

function Inspector({
  locale,
  inspector,
  standalone = false,
}: {
  locale: MatchingWorkspaceLocale;
  inspector: MatchingScreenViewInspector;
  standalone?: boolean;
}) {
  const { actions } = inspector;
  const fileTitle = locale === "ru" ? "Сведения о файле" : "File details";
  return (
    <section
      data-matching-inspector
      aria-label={standalone ? fileTitle : inspector.ariaLabel}
      className={standalone ? surfacePanel : matchingInspectorPanel}
    >
      <div className={standalone ? "min-w-0" : matchingInspectorContent}>
        <div className="flex flex-wrap items-baseline justify-between gap-x-3">
          <h2 className={sectionHeadingClass}>
            {standalone ? fileTitle : inspector.title}
          </h2>
          {inspector.source?.analysisHref ? (
            <a
              className="inline-flex min-h-8 items-center rounded text-sm text-[var(--accent)] underline underline-offset-3 focus-visible:outline-2 focus-visible:outline-[var(--focus)]"
              href={inspector.source.analysisHref}
            >
              {locale === "ru" ? "Полный анализ" : "Full analysis"}
            </a>
          ) : null}
        </div>
        {inspector.context ? (
          <p className="mt-1 text-sm wrap-anywhere">{inspector.context}</p>
        ) : inspector.evidence?.fileName ? (
          <p className="mt-1 text-sm wrap-anywhere">
            {inspector.evidence.fileName}
          </p>
        ) : null}
        {inspector.source && !inspector.evidence ? (
          <MatchingSourceDetails
            key={inspector.source.id}
            source={inspector.source}
            locale={locale}
            showOriginals
          />
        ) : null}
        {inspector.evidence ? (
          <MatchingEvidenceInspector
            position={inspector.evidence.position}
            rawTags={inspector.evidence.rawTags}
            displayTags={inspector.evidence.displayTags}
            candidate={inspector.evidence.candidate}
            locale={locale}
          />
        ) : !inspector.source && !standalone ? (
          <p className="mt-2 text-sm text-[var(--muted)]">
            {inspector.emptyText}
          </p>
        ) : null}
        {inspector.source && inspector.evidence ? (
          <details className="mt-2 text-sm">
            <summary className="cursor-pointer rounded font-medium focus-visible:outline-2 focus-visible:outline-[var(--focus)]">
              {fileTitle}
            </summary>
            <div className="mt-2">
              <MatchingSourceDetails
                source={inspector.source}
                locale={locale}
                showOriginals={false}
              />
            </div>
          </details>
        ) : null}
      </div>
      {actions ? (
        <aside
          data-matching-actions
          className={
            standalone
              ? "mt-3 flex flex-wrap items-start gap-2"
              : matchingInspectorActions
          }
          aria-label={actions.ariaLabel}
        >
          {actions.error ? (
            <p
              role="alert"
              className="w-full rounded-lg border border-[color-mix(in_srgb,var(--error)_25%,transparent)] bg-[var(--error-soft)] p-2.5 text-sm text-[var(--error)]"
            >
              {actions.error}
            </p>
          ) : null}
          {actions.notice ? (
            <p
              role="status"
              className="w-full rounded-lg border border-[color-mix(in_srgb,var(--success)_25%,transparent)] bg-[var(--success-soft)] p-2.5 text-sm text-[var(--success)]"
            >
              {actions.notice}
            </p>
          ) : null}
          {actions.stale ? <p role="status">{actions.stale}</p> : null}
          {actions.buttons.map((button) => (
            <AppButton
              key={button.label}
              isDisabled={button.disabled}
              onPress={button.onPress}
            >
              {button.label}
            </AppButton>
          ))}
        </aside>
      ) : null}
    </section>
  );
}

function EmptyBoard({
  board,
  locale,
  sourceSort,
  onSourceSortChange,
  hidden = false,
}: {
  board: MatchingScreenViewEmptyBoard;
  locale: MatchingWorkspaceLocale;
  sourceSort: SourceFileSort;
  onSourceSortChange: (sort: SourceFileSort) => void;
  hidden?: boolean;
}) {
  const collator = useMemo(
    () => new Intl.Collator(locale, { numeric: true, sensitivity: "base" }),
    [locale],
  );
  const sources = useMemo(
    () =>
      [...board.sources.members].sort((left, right) =>
        compareSourceFiles(
          sourceOrderKey(left),
          sourceOrderKey(right),
          sourceSort,
          collator,
        ),
      ),
    [board.sources.members, collator, sourceSort],
  );
  return (
    <>
      <section
        data-matching-positions
        className={matchingBoardClass.panel}
        aria-labelledby="assignment-board-title"
      >
        <h2 id="assignment-board-title" className={matchingBoardClass.heading}>
          {board.positions.heading}
        </h2>
        {board.positions.loading ? (
          <p role="status" className={matchingBoardClass.instructions}>
            {board.positions.loading}
          </p>
        ) : board.positions.error ? (
          <AppButton
            isDisabled={board.positions.error.disabled}
            onPress={board.positions.error.onPress}
          >
            {board.positions.error.label}
          </AppButton>
        ) : (
          <p className={matchingBoardClass.instructions}>
            {board.positions.instruction}
          </p>
        )}
      </section>
      <section
        data-matching-sources
        className={matchingBoardClass.panel}
        aria-labelledby="matching-sources-title"
      >
        <h2 id="matching-sources-title" className={matchingBoardClass.heading}>
          {board.sources.heading}
        </h2>
        <p className={matchingBoardClass.instructions}>
          {board.sources.instruction}
        </p>
        <MatchingSourceSortSelect
          locale={locale}
          value={sourceSort}
          onChange={onSourceSortChange}
          disabled={sources.length < 2}
          hidden={hidden}
        />
        {sources.length ? (
          <ul className={matchingBoardClass.list}>
            {sources.map((member) => (
              <li
                key={member.id}
                className={matchingBoardClasses(
                  matchingBoardClass.source,
                  matchingBoardClass.listItem,
                )}
              >
                {member.path ? (
                  <details className="min-w-0">
                    <summary
                      aria-label={member.path}
                      className={matchingBoardClasses(
                        "cursor-pointer rounded text-xs marker:text-[var(--muted)]",
                        matchingBoardClass.focusRing,
                      )}
                    >
                      <span className="inline-block max-w-[calc(100%_-_1rem)] align-middle">
                        <MatchingSourcePathLabel source={member} />
                      </span>
                    </summary>
                    <p className="m-0 mt-1 wrap-anywhere text-xs text-[var(--muted)]">
                      {member.path}
                    </p>
                  </details>
                ) : (
                  <MatchingSourcePathLabel source={member} />
                )}
              </li>
            ))}
          </ul>
        ) : (
          <p className={matchingBoardClass.empty}>{board.sources.emptyText}</p>
        )}
      </section>
    </>
  );
}

export function MatchingScreenView({
  model,
}: {
  model: MatchingScreenViewModel;
}) {
  const workspace = model.kind === "workspace";
  const compact = workspace && Boolean(model.sourceReview);
  const spacedSections =
    workspace && Boolean(model.status || model.groupSelect || model.review);
  return (
    <section
      data-matching-screen={workspace ? "" : undefined}
      hidden={model.hidden}
      aria-labelledby={model.heading.id}
      className={`${workspace ? workspaceSectionClass : pageSectionClass}${compact ? " space-y-3" : spacedSections ? " space-y-4" : ""}`}
      onKeyDown={
        workspace
          ? (event) => {
              if (event.key === "Escape") model.onEscape?.();
            }
          : undefined
      }
    >
      <ScreenHeader
        heading={model.heading}
        workspace={workspace}
        compact={compact}
      />
      <MatchingScreenContent model={model} />
    </section>
  );
}

function MatchingScreenContent({ model }: { model: MatchingScreenViewModel }) {
  const [sourceSort, setSourceSort] = useState<SourceFileSort>("track");
  const previewHeading = useRef<HTMLHeadingElement>(null);
  const lastRevision = useRef<string | undefined>(undefined);
  const previewRevision =
    model.kind === "workspace" ? model.preview?.revision : undefined;
  const visible = !model.hidden;
  useEffect(() => {
    if (lastRevision.current === previewRevision) return;
    lastRevision.current = previewRevision;
    if (!previewRevision || !visible) return;
    const reduced = window.matchMedia?.(
      "(prefers-reduced-motion: reduce)",
    ).matches;
    focusView(previewHeading.current, {
      scroll: { block: "start", behavior: reduced ? "auto" : "smooth" },
      scrollFirst: true,
      preventScroll: true,
    });
  }, [previewRevision, visible]);
  if (model.kind === "loading" || model.kind === "error") {
    return (
      <>
        <p role={model.kind === "loading" ? "status" : "alert"}>
          {model.message}
        </p>
        {model.kind === "error" && model.retry ? (
          <AppButton
            isDisabled={model.retry.disabled}
            onPress={model.retry.onPress}
          >
            {model.retry.label}
          </AppButton>
        ) : null}
      </>
    );
  }

  if (model.kind === "missing") {
    return model.message ? <p role="alert">{model.message}</p> : null;
  }

  if (model.kind === "receipt") {
    return <MatchingSavedReceiptView key={model.body.key} model={model.body} />;
  }

  const { inspector, recording, footer, preview } = model;
  const board = model.board;

  return (
    <>
      {model.feedback ? (
        <div className="mb-3 min-w-0" data-matching-feedback>
          <div
            role="status"
            aria-live="polite"
            className={
              model.feedback.visible
                ? "m-0 rounded-lg border border-[var(--line)] bg-[var(--accent-soft)] px-3.5 py-2 text-sm text-[var(--ink)]"
                : "m-0 min-h-0 text-sm text-[var(--muted)]"
            }
          >
            {model.feedback.text}
          </div>
        </div>
      ) : null}
      {model.summary ? (
        <div className="incoming-summary mb-4 flex flex-wrap items-center gap-x-6 gap-y-2 rounded-lg border border-[var(--line)] bg-[var(--raised)] px-4 py-2.5 text-sm text-[var(--muted)] min-[1400px]:shrink-0">
          <strong className="text-[var(--ink)]">
            {model.summary.assigned}
          </strong>
          <span>{model.summary.free}</span>
          <span>{model.summary.detail}</span>
        </div>
      ) : null}
      {model.status?.loading ? (
        <p role="status">{model.status.loading}</p>
      ) : null}
      {model.status?.error ? <p role="alert">{model.status.error}</p> : null}
      {model.groupSelect ? (
        <label className="flex max-w-2xl flex-wrap items-center gap-x-3 gap-y-1 text-sm font-medium">
          {model.groupSelect.label}
          <select
            className="min-w-0 flex-1 basis-48 rounded border border-[var(--control)] bg-[var(--surface)] p-1.5"
            value={model.groupSelect.value}
            onChange={(event) =>
              model.groupSelect?.onChange(event.target.value)
            }
          >
            {model.groupSelect.options.map((option) => (
              <option key={option.value} value={option.value}>
                {option.label}
              </option>
            ))}
          </select>
        </label>
      ) : null}
      {model.evaluation?.loading ? (
        <p role="status">{model.evaluation.loading}</p>
      ) : null}
      {model.evaluation?.error ? (
        <div role="alert" className="space-y-2">
          <p>{model.evaluation.error.text}</p>
          <AppButton
            isDisabled={model.evaluation.error.retry.disabled}
            onPress={model.evaluation.error.retry.onPress}
          >
            {model.evaluation.error.retry.label}
          </AppButton>
        </div>
      ) : null}
      {model.authority ? (
        <section
          className="flex flex-wrap items-center gap-x-3 gap-y-2 text-sm"
          aria-labelledby="authority-title"
        >
          <h2
            id="authority-title"
            className={model.authority.mode ? "font-semibold" : "sr-only"}
          >
            {model.authority.mode ?? model.authority.heading}
          </h2>
          {model.authority.notice ? (
            <p
              role="status"
              className="mt-2 rounded-lg border border-[color-mix(in_srgb,var(--success)_25%,transparent)] bg-[var(--success-soft)] p-3 text-sm text-[var(--success)]"
            >
              {model.authority.notice}
            </p>
          ) : null}
          {model.authority.returnToAutomatic ? (
            <AppButton
              isDisabled={model.authority.returnToAutomatic.disabled}
              onPress={model.authority.returnToAutomatic.onPress}
            >
              {model.authority.returnToAutomatic.label}
            </AppButton>
          ) : null}
          {model.authority.refresh ? (
            <AppButton
              isDisabled={model.authority.refresh.disabled}
              onPress={model.authority.refresh.onPress}
            >
              {model.authority.refresh.label}
            </AppButton>
          ) : null}
        </section>
      ) : null}
      {model.evaluation?.unavailable ? (
        <p className="rounded-lg border border-[color-mix(in_srgb,var(--warning)_30%,transparent)] bg-[var(--warning-soft)] p-3 text-sm text-[var(--warning)]">
          {model.evaluation.unavailable}
        </p>
      ) : null}
      {model.automaticHistory !== undefined ? (
        <MatchingAutomaticHistoryView
          key={`automatic-history:${model.groupSelect?.value ?? ""}`}
          history={model.automaticHistory}
          locale={model.locale}
        />
      ) : null}
      <MatchingReviewSearchView
        locale={model.locale}
        createLocalReleaseHref={model.createLocalReleaseHref}
        search={model.search}
        sourceTags={inspector.source?.tags}
        preparation={model.preparation}
      >
        {model.review ? <ReviewSelection review={model.review} /> : null}
      </MatchingReviewSearchView>
      {!board && model.sourceReview ? (
        <>
          {model.sourceReview.loading ? (
            <p role="status">{model.sourceReview.loading}</p>
          ) : null}
          {model.sourceReview.retry ? (
            <AppButton
              isDisabled={model.sourceReview.retry.disabled}
              onPress={model.sourceReview.retry.onPress}
            >
              {model.sourceReview.retry.label}
            </AppButton>
          ) : null}
          <div
            data-matching-workspace
            className="grid items-start gap-3 md:grid-cols-[minmax(0,1.3fr)_minmax(0,1fr)]"
          >
            <MatchingSourceList
              {...model.sourceReview}
              selectedId={inspector.source?.id}
              locale={model.locale}
              sort={sourceSort}
              onSortChange={setSourceSort}
              hidden={model.hidden}
            />
            {inspector.source || inspector.actions ? (
              <Inspector
                locale={model.locale}
                inspector={inspector}
                standalone
              />
            ) : null}
          </div>
        </>
      ) : (
        <MatchingWorkspaceLayout>
          {board ? (
            <MatchingBoard
              {...board}
              hidden={model.hidden}
              sourceSort={sourceSort}
              onSourceSortChange={setSourceSort}
            />
          ) : model.emptyBoard ? (
            <EmptyBoard
              board={model.emptyBoard}
              locale={model.locale}
              sourceSort={sourceSort}
              onSourceSortChange={setSourceSort}
              hidden={model.hidden}
            />
          ) : null}
          <Inspector locale={model.locale} inspector={inspector} />
        </MatchingWorkspaceLayout>
      )}
      {recording && (
        <section
          className={`matching-recording ${surfacePanel} mt-3 min-[1400px]:max-h-[25dvh] min-[1400px]:shrink-0 min-[1400px]:overflow-y-auto`}
        >
          <h2 className={sectionHeadingClass}>{recording.title}</h2>
          <form
            className="flex flex-wrap items-end gap-[7px] [&_.ui-field]:min-w-[190px] [&_.ui-field]:flex-1"
            onSubmit={(event) => {
              event.preventDefault();
              recording.onSubmit();
            }}
          >
            <TextField
              className={recordingFieldClass}
              aria-label={recording.ariaSearchLabel}
              value={recording.query}
              onChange={recording.onQueryChange}
            >
              <Label className="ui-label mb-1 block text-xs font-medium text-[var(--muted)]">
                {recording.queryLabel}
              </Label>
              <Input id="recording-query" className={recordingInputClass} />
            </TextField>
            <AppButton type="submit">{recording.searchLabel}</AppButton>
            <AppButton onPress={recording.onClose}>
              {recording.closeLabel}
            </AppButton>
          </form>
          <p>{recording.hint}</p>
          <ul>
            {recording.results.map((result) => (
              <li key={result.key}>
                {result.title} · {result.releaseTitle} · {result.duration}{" "}
                <AppButton onPress={result.onLink}>
                  {result.linkLabel}
                </AppButton>
              </li>
            ))}
          </ul>
        </section>
      )}
      {footer && (
        <div className="matching-commit m-0 mt-4 flex flex-wrap items-center justify-between gap-x-5 gap-y-2 rounded-xl border border-[var(--line)] bg-[var(--surface)] px-4 py-3 shadow-[var(--shadow)] max-[520px]:items-stretch">
          <strong className="text-sm font-semibold text-[var(--ink)]">
            {footer.assignedLabel}
          </strong>
          <span className="min-w-[220px] flex-1 text-xs text-[var(--muted)] max-[800px]:hidden">
            {footer.summary}
          </span>
          <AppButton
            className="max-[520px]:w-full"
            isDisabled={footer.previewDisabled}
            onPress={footer.onPreview}
          >
            {footer.previewLabel}
          </AppButton>
        </div>
      )}
      {preview && (
        <MatchingPreview
          locale={model.locale}
          headingRef={previewHeading}
          heading={preview.heading}
          releaseTitle={preview.releaseTitle}
          summary={preview.summary}
          rows={preview.rows}
          notice={preview.notice}
          primary={preview.primary}
          secondary={preview.secondary}
        >
          {preview.details?.items.length ? (
            <div className="mt-2 text-sm">
              <h3 className="font-medium">{preview.details.heading}</h3>
              <ul className="list-inside list-disc">
                {preview.details.items.map((item) => (
                  <li key={item.key}>
                    {item.title}: {item.text}
                  </li>
                ))}
              </ul>
            </div>
          ) : null}
        </MatchingPreview>
      )}
      {model.tagComparison ? (
        <IncomingTagComparisonView
          key={`tag-comparison:${model.groupSelect?.value ?? ""}`}
          locale={model.locale}
          source={model.tagComparison}
        />
      ) : null}
      {model.encoding ? (
        <IncomingTagEncodingReviewOutlet
          source={model.encoding}
          locale={model.locale}
        />
      ) : null}
    </>
  );
}
