import { firstPublicationPreviewMessages } from "../library/firstPublicationPreviewMessages";
import {
  LibraryPositionConfirmButton,
  LibraryPositionPreviewButton,
} from "../library/LibraryPositionWorkspace";
import { releaseControlFieldsetClass } from "../library/libraryReleaseControlStyles";
import {
  type PublicationPreviewDetailsState,
  PublicationPreviewDetailsView,
  type PublicationPreviewSourceChoice,
} from "../library/PublicationPreviewDetailsView";
import {
  type ContextPublicationPreviewDialogControl,
  ContextPublicationPreviewDialogView,
} from "./ContextPublicationPreviewDialogView";

export type { ContextPublicationPreviewDialogControl } from "./ContextPublicationPreviewDialogView";

export type ContextPublicationPreviewWorkflow =
  | "first"
  | "comparison"
  | "matching_receipt"
  | "retained_same_path";

export type ContextPublicationPreviewMode = "ordinary" | "forced";

export interface ContextPublicationPreviewWorkflowControl {
  disabled: boolean;
  mode: ContextPublicationPreviewMode;
  namePrefix: string;
  onChange: (workflow: "comparison" | "retained_same_path") => void;
  onModeChange: (mode: ContextPublicationPreviewMode) => void;
  workflow: ContextPublicationPreviewWorkflow;
}

export interface ContextPublicationPreviewPlanControl {
  disabled: boolean;
  pending?: boolean;
  onPreview: () => void;
}

export interface ContextPublicationPreviewConfirmControl {
  disabled: boolean;
  label: "publish" | "retainedRepublish" | "prepareLyrics" | "prepareCover";
  pending?: boolean;
  onConfirm: () => void;
}

export interface ContextPublicationPreviewViewProps {
  locale: "en" | "ru";
  error?: string;
  readOnly?: boolean;
  reason?: string;
  notices?: readonly string[];
  details?: PublicationPreviewDetailsState;
  sourceGroupName: string;
  onSourceChoice?: (choice: PublicationPreviewSourceChoice | null) => void;
  onRefresh?: () => void;
  workflowControl?: ContextPublicationPreviewWorkflowControl;
  planControl?: ContextPublicationPreviewPlanControl;
  confirmControl?: ContextPublicationPreviewConfirmControl;
  /** Opt-in: render launch actions and the preview in a modal. */
  dialogControl?: ContextPublicationPreviewDialogControl;
}

export function ContextPublicationPreviewView(
  props: ContextPublicationPreviewViewProps,
) {
  const {
    locale,
    error,
    readOnly,
    reason,
    notices,
    details,
    sourceGroupName,
    onSourceChoice,
    onRefresh,
    workflowControl,
    planControl,
    confirmControl,
    dialogControl,
  } = props;
  const copy = firstPublicationPreviewMessages[locale];

  if (dialogControl)
    return (
      <ContextPublicationPreviewDialogView
        key={JSON.stringify([
          sourceGroupName,
          Boolean(workflowControl),
          dialogControl.admissionRevision,
        ])}
        {...props}
        dialogControl={dialogControl}
      />
    );

  return (
    <section className="min-w-0 space-y-3" aria-label={copy.section}>
      {workflowControl && (
        <>
          <fieldset
            className={`${releaseControlFieldsetClass} space-y-2`}
            disabled={workflowControl.disabled}
          >
            <legend className="font-medium">{copy.currentWorkflow}</legend>
            <label className="block">
              <input
                type="radio"
                className="accent-[var(--accent)]"
                name={`current-workflow-${workflowControl.namePrefix}`}
                checked={workflowControl.workflow === "comparison"}
                onChange={() => workflowControl.onChange("comparison")}
              />{" "}
              {copy.currentCompare}
            </label>
            <label className="block">
              <input
                type="radio"
                className="accent-[var(--accent)]"
                name={`current-workflow-${workflowControl.namePrefix}`}
                checked={workflowControl.workflow === "retained_same_path"}
                onChange={() => workflowControl.onChange("retained_same_path")}
              />{" "}
              {copy.retainedRepublish}
            </label>
          </fieldset>
          {workflowControl.workflow === "comparison" && (
            <p role="note">{copy.comparisonReadOnly}</p>
          )}
          <fieldset
            className={`${releaseControlFieldsetClass} space-y-2`}
            disabled={workflowControl.disabled}
          >
            <legend className="font-medium">{copy.mode}</legend>
            <label className="block">
              <input
                type="radio"
                className="accent-[var(--accent)]"
                name={`comparison-mode-${workflowControl.namePrefix}`}
                checked={workflowControl.mode === "ordinary"}
                onChange={() => workflowControl.onModeChange("ordinary")}
              />{" "}
              {copy.ordinary}
            </label>
            <label className="block">
              <input
                type="radio"
                className="accent-[var(--accent)]"
                name={`comparison-mode-${workflowControl.namePrefix}`}
                checked={workflowControl.mode === "forced"}
                onChange={() => workflowControl.onModeChange("forced")}
              />{" "}
              {copy.forced}
            </label>
          </fieldset>
        </>
      )}
      {planControl && (
        <LibraryPositionPreviewButton
          locale={locale}
          pending={planControl.pending}
          disabled={planControl.disabled}
          onPreview={planControl.onPreview}
        />
      )}
      {error && (
        <p role="alert" className="text-[var(--error)]">
          {error}
        </p>
      )}
      {readOnly && workflowControl?.workflow !== "comparison" && (
        <p role="note">{copy.comparisonReadOnly}</p>
      )}
      {(reason || notices?.length) && (
        <p>{[reason, ...(notices ?? [])].join(" · ")}</p>
      )}
      {details && (
        <PublicationPreviewDetailsView
          locale={locale}
          state={details}
          sourceGroupName={sourceGroupName}
          onSourceChoice={onSourceChoice}
          onRefresh={onRefresh}
        />
      )}
      {!readOnly && confirmControl && (
        <LibraryPositionConfirmButton
          locale={locale}
          label={confirmControl.label}
          pending={confirmControl.pending}
          disabled={confirmControl.disabled}
          onConfirm={confirmControl.onConfirm}
        />
      )}
    </section>
  );
}
