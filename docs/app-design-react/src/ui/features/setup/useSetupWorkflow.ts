import { useState } from "react";
import { pushHashState } from "../../app/hashLocation";
import { meloTrovePaths } from "../../app/MeloTroveRoute";
import type {
  SetupScreenLayoutProps,
  SetupWorkflowViewProps,
} from "./SetupScreenView";
import { type SetupMessageKey, setupMessages } from "./setupMessages";
import { setupStepValidation } from "./setupStepValidation";
import { useSetupStepNavigation } from "./useSetupStepNavigation";

/** Bind readiness and accepted host commands to the portable wizard. */
export function useSetupWorkflow({
  workflow,
  locale,
  publication,
  summaryValues,
  ...content
}: SetupWorkflowViewProps): SetupScreenLayoutProps {
  const copy = setupMessages[locale];
  const { readiness, persistedStep, onPersistStep, routed } = workflow;
  const validation = setupStepValidation(readiness);
  const { step, navigate } = useSetupStepNavigation({
    persistedStep,
    onPersistStep,
    readyStep: routed ? validation.readyStep : undefined,
  });

  const [feedback, setFeedback] = useState<{
    step: number;
    key: SetupMessageKey | "checked";
  }>();
  const [seenStep, setSeenStep] = useState(step);
  if (seenStep !== step) {
    setSeenStep(step);
    if (feedback?.step !== step) setFeedback(undefined);
  }
  const text =
    feedback?.step === step
      ? feedback.key === "checked"
        ? (workflow.summaryCheckedNotice ?? copy.serverStateUpdated)
        : copy[feedback.key]
      : undefined;
  function changeStep(next: number) {
    if (next === 2) workflow.resetLrclibDraft();
    setFeedback(undefined);
    navigate(next);
  }
  function next() {
    if (readiness.platformBlocked) return;
    const issue = validation.nextIssue(step);
    if (issue) {
      setFeedback({ step, key: issue });
      return;
    }
    if (step === 0 && !workflow.saveToolsDirectory()) return;
    if (step === 2 && !workflow.savePublication()) return;
    if (step === 3) {
      if (workflow.finish()) pushHashState(meloTrovePaths.home);
      return;
    }
    changeStep(step + 1);
  }

  return {
    ...content,
    locale,
    wizard: {
      step,
      help: step === 3 ? workflow.summaryHelp : undefined,
      error: readiness.platformBlocked
        ? copy.conflicts
        : step === 0
          ? text
          : undefined,
      notice: step === 0 ? undefined : text,
      nextDisabled: validation.nextDisabled(step),
      onBack: () => changeStep(step - 1),
      onNext: next,
    },
    publication: {
      ...publication,
      directory: {
        ...publication.directory,
        fields: publication.directory.fields.map((field) => ({
          ...field,
          onSelect: (path) =>
            setFeedback(
              field.onSelect(path)
                ? undefined
                : { step: 2, key: "missingPublication" },
            ),
        })),
      },
    },
    summary: {
      locale,
      status: {
        healthy: validation.summaryHealthy,
        problems: [
          ...(readiness.platformBlocked ? [copy.conflicts] : []),
          ...(!readiness.pathChecked ? [copy.missingPath] : []),
          ...(!readiness.toolsReady ? [copy.missingTools] : []),
          ...(!validation.publicationReady || !readiness.outputValid
            ? [copy.missingPublication]
            : []),
          ...(!readiness.catalogReady ? [copy.missingGenres] : []),
        ],
      },
      values: summaryValues,
    },
    summaryRecheck: {
      label: copy.updateCheck,
      disabled: readiness.platformBlocked,
      onPress: () => {
        if (!readiness.providerVerified || !readiness.catalogReady) {
          changeStep(2);
          setFeedback({
            step: 2,
            key: readiness.providerVerified
              ? "missingGenres"
              : "musicBrainzUnavailable",
          });
        } else setFeedback({ step, key: "checked" });
      },
    },
  };
}
