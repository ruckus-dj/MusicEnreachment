import { type Ref, useEffect, useRef, useState } from "react";
import { Input, Label, TextField } from "react-aria-components";
import { AppBreadcrumbs } from "../../components/AppBreadcrumbs";
import { AppButton } from "../../components/AppButton";
import { focusView } from "../../components/useViewFocus";
import type { ManualReleasePreparationSource } from "./ManualReleasePreparationOutlet";
import type { ManualSearchSource } from "./ManualSearchOutlet";
import {
  type MatchingAutomaticHistory,
  MatchingAutomaticHistoryView,
} from "./MatchingAutomaticHistoryView";
import { MatchingBoard, type MatchingBoardProps } from "./MatchingBoard";
import type { MatchingBoardSource } from "./MatchingBoardSourceLabel";
import { MatchingPreview, type MatchingPreviewRow } from "./MatchingPreview";
import { MatchingReviewSearchView } from "./MatchingReviewSearchView";
import {
  type MatchingSavedReceiptModel,
  MatchingSavedReceiptView,
} from "./MatchingSavedReceiptView";
import {
  MatchingFileDetails,
  type MatchingSourceInspection,
  MatchingSourceList,
} from "./MatchingSourceReview";
import { MatchingWorkspaceLayout } from "./MatchingWorkspaceLayout";
import type { SourceFileSort } from "./sourceFileOrder";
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
  shortTitle?: string;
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
  groupId?: string;
  navigation?: {
    previous?: string;
    next?: string;
    index: number;
    total: number;
  };
  pairReview?: {
    reason?: string;
    explanation?: string;
    threshold: number;
    pairs: readonly {
      sourceId: string;
      trackId: string;
      file: string;
      position: string;
      score: number;
    }[];
  };
  selectedEdition?: { title: string; detail: string };
  compilation?: boolean;
  prepareReleaseId?: string;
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

const pageTitleClass =
  "m-0 mt-2 text-[26px]/[1.2] font-semibold tracking-[-.02em] [text-wrap:balance]";
const sectionHeadingClass = "m-0 mb-3 text-base font-semibold";
const surfacePanel =
  "min-w-0 rounded-xl border border-[var(--line)] bg-[var(--surface)] p-4";
const recordingFieldClass = "min-w-0";
const recordingInputClass =
  "h-9 min-w-0 w-full rounded-lg border border-[var(--line)] bg-[var(--surface)] px-3 text-sm text-[var(--ink)] hover:border-[var(--control)] focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:outline-offset-0";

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

export function MatchingScreenView({
  model,
}: {
  model: MatchingScreenViewModel;
}) {
  const { heading } = model;
  if (model.kind === "workspace")
    return (
      <Desk
        key={
          model.groupId ??
          model.groupSelect?.value ??
          model.board?.groupId ??
          heading.id
        }
        model={model}
      />
    );
  return (
    <section hidden={model.hidden} className={pageSectionClass}>
      <AppBreadcrumbs
        label={heading.backLabel}
        items={[
          { id: "back", label: heading.backLabel, href: heading.backHref },
          { id: "current", label: heading.title },
        ]}
      />
      <h1
        className={pageTitleClass}
        ref={heading.headingRef}
        id={heading.id}
        tabIndex={-1}
      >
        {heading.title}
      </h1>
      <Outcome model={model} />
    </section>
  );
}

function Outcome({
  model,
}: {
  model: Exclude<MatchingScreenViewModel, MatchingScreenViewWorkspace>;
}) {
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
}

function Desk({ model }: { model: MatchingScreenViewWorkspace }) {
  const {
    board,
    locale,
    heading,
    inspector,
    sourceReview,
    preview,
    recording,
    selectedEdition,
    navigation,
    groupSelect,
  } = model;
  const ru = locale === "ru";
  const [sort, setSort] = useState<SourceFileSort>("track");
  const [searchFor, change] = useState<string | null>();
  const release = board?.release;
  const preparing =
    "releaseId" in model.preparation
      ? model.preparation.releaseId
      : model.prepareReleaseId;
  const searching =
    !release ||
    release.release_id === searchFor ||
    Boolean(preparing && searchFor === undefined);
  const previewHeading = useRef<HTMLHeadingElement>(null);
  const revision = preview?.revision;
  useEffect(() => {
    if (revision && !model.hidden)
      focusView(previewHeading.current, { preventScroll: true });
  }, [revision, model.hidden]);
  const switchAction = board && (
    <AppButton
      size="sm"
      onPress={() => change(searching ? null : release?.release_id)}
    >
      {searching
        ? ru
          ? "К трекам"
          : "Back to tracks"
        : ru
          ? "Сменить издание"
          : "Change edition"}
    </AppButton>
  );
  const editionHeader = (
    <div className="flex w-full min-w-0 items-center justify-between gap-2">
      <div className="min-w-0">
        <h2
          className="truncate font-semibold"
          title={selectedEdition?.title ?? release?.title}
        >
          {selectedEdition?.title ?? release?.title}
        </h2>
        {selectedEdition && (
          <p
            className="truncate text-xs text-[var(--muted)]"
            title={selectedEdition.detail}
          >
            {selectedEdition.detail}
          </p>
        )}
      </div>
      {switchAction}
    </div>
  );
  const source = inspector.source;
  const search = model.search;
  const editionSearch: ManualSearchSource =
    "searchData" in search
      ? {
          ...search,
          onSelect(selection) {
            const accepted = search.onSelect(selection);
            if (accepted) change(null);
            return accepted;
          },
        }
      : search;
  const { actions } = inspector;
  return (
    <section
      data-matching-screen=""
      data-fill-window=""
      hidden={model.hidden}
      aria-labelledby={heading.id}
      className={`${pageSectionClass} flex h-full min-h-[360px] flex-col gap-2 overflow-clip`}
      onKeyDown={(event) => {
        if (
          event.key === "Escape" &&
          !event.defaultPrevented &&
          !(event.target instanceof Element && event.target.closest("dialog"))
        )
          model.onEscape?.();
      }}
    >
      <header className="flex min-h-9 items-center gap-3">
        <a
          className="shrink-0 rounded text-sm text-[var(--muted)] hover:underline"
          href={heading.backHref}
          aria-label={heading.backLabel}
        >
          ← <span className="max-[700px]:hidden">{heading.backLabel}</span>
        </a>
        <h1
          id={heading.id}
          ref={heading.headingRef}
          tabIndex={-1}
          title={heading.title}
          aria-label={heading.title}
          className="min-w-0 flex-1 truncate font-semibold"
        >
          <span className="max-[700px]:hidden">{heading.title}</span>
          <span className="min-[700px]:hidden">
            {heading.shortTitle ?? heading.title}
          </span>
        </h1>
        {navigation ? (
          <nav
            className="flex items-center gap-1 tabular-nums"
            aria-label={groupSelect?.label ?? (ru ? "Группы" : "Groups")}
          >
            {navigation.previous && (
              <a
                className="grid size-9 place-items-center rounded text-xl hover:bg-[var(--raised)]"
                aria-label={ru ? "Предыдущая группа" : "Previous group"}
                href={navigation.previous}
              >
                ‹
              </a>
            )}
            <span className="whitespace-nowrap text-sm">
              {navigation.index} / {navigation.total}
            </span>
            {navigation.next && (
              <a
                className="grid size-9 place-items-center rounded text-xl hover:bg-[var(--raised)]"
                aria-label={ru ? "Следующая группа" : "Next group"}
                href={navigation.next}
              >
                ›
              </a>
            )}
          </nav>
        ) : (
          groupSelect && (
            <select
              className="w-1/3 truncate rounded border p-1"
              aria-label={groupSelect.label}
              value={groupSelect.value}
              onChange={(event) => groupSelect.onChange(event.target.value)}
            >
              {groupSelect.options.map((option) => (
                <option key={option.value} value={option.value}>
                  {option.label}
                </option>
              ))}
            </select>
          )
        )}
      </header>
      <div className="max-h-[20dvh] shrink-0 overflow-y-auto empty:hidden">
        {model.status?.loading ? (
          <p role="status">{model.status.loading}</p>
        ) : null}
        {model.status?.error ? <p role="alert">{model.status.error}</p> : null}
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
        {sourceReview?.loading && <p role="status">{sourceReview.loading}</p>}
        {sourceReview?.retry && (
          <AppButton
            onPress={sourceReview.retry.onPress}
            isDisabled={sourceReview.retry.disabled}
          >
            {sourceReview.retry.label}
          </AppButton>
        )}
        {actions && (
          <aside
            data-matching-actions
            aria-label={actions.ariaLabel}
            className="flex flex-wrap items-center gap-2"
          >
            {actions.error && <p role="alert">{actions.error}</p>}
            {actions.notice && <p role="status">{actions.notice}</p>}
            {actions.stale && <p role="status">{actions.stale}</p>}
            {actions.buttons.map((button) => (
              <AppButton
                key={button.label}
                onPress={button.onPress}
                isDisabled={button.disabled}
              >
                {button.label}
              </AppButton>
            ))}
          </aside>
        )}
      </div>
      <div hidden={!!preview} className="min-h-0 flex-1">
        <MatchingWorkspaceLayout
          model={model}
          searching={searching}
          details={
            source && (
              <MatchingFileDetails
                key={source.id}
                source={source}
                position={searching ? undefined : inspector.evidence?.position}
                candidate={inspector.evidence?.candidate}
                capturedTags={inspector.evidence?.rawTags}
                locale={locale}
              />
            )
          }
        >
          {board ? (
            <MatchingBoard
              {...board}
              hidden={model.hidden}
              positionsHidden={searching}
              editionHeader={editionHeader}
              sourceSort={sort}
              onSourceSortChange={setSort}
            />
          ) : sourceReview ? (
            <MatchingSourceList
              {...sourceReview}
              selectedId={source?.id}
              locale={locale}
              sort={sort}
              onSortChange={setSort}
              hidden={model.hidden}
            />
          ) : (
            <MatchingSourceList
              heading={
                model.emptyBoard?.sources.heading ?? (ru ? "Файлы" : "Files")
              }
              sources={model.emptyBoard?.sources.members ?? []}
              emptyText={
                model.emptyBoard?.sources.emptyText ?? inspector.emptyText
              }
              onSelect={() => {}}
              locale={locale}
              sort={sort}
              onSortChange={setSort}
            />
          )}
          <section
            hidden={!searching}
            data-edition-search
            className="flex min-h-0 flex-col gap-2 overflow-auto rounded-xl border border-[var(--line)] bg-[var(--surface)] p-3"
          >
            <div className="flex items-center justify-between gap-2">
              <h2 className="font-semibold">
                {ru ? "Подобрать издание" : "Find an edition"}
              </h2>
              {switchAction}
            </div>
            {model.automaticHistory && (
              <MatchingAutomaticHistoryView
                history={model.automaticHistory}
                locale={locale}
              />
            )}
            <MatchingReviewSearchView
              locale={locale}
              createLocalReleaseHref={model.createLocalReleaseHref}
              search={editionSearch}
              compilation={model.compilation}
              sourceTags={source?.tags}
              preparation={model.preparation}
            >
              {model.review && <ReviewSelection review={model.review} />}
            </MatchingReviewSearchView>
          </section>
        </MatchingWorkspaceLayout>
      </div>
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
      {preview && (
        <div className="min-h-0 flex-1 overflow-y-auto" key={preview.revision}>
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
        </div>
      )}
    </section>
  );
}
