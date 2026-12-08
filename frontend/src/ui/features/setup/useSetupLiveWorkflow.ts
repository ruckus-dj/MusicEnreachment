import { useEffect, useRef, useState } from "react";
import {
  pushHashState,
  replaceHashState,
  useHashObservation,
} from "../../app/hashLocation";
import type {
  SetupLiveViewProps,
  SetupScreenLayoutProps,
} from "./SetupScreenView";
import {
  type SetupFeedback,
  setupFeedback,
  setupFeedbackText,
  setupMessages,
} from "./setupMessages";
import { isSetupHash, setupStepHref, setupStepIndex } from "./setupStepRoute";
import { boundSetupStep } from "./useSetupStepNavigation";

type LiveWorkflow = SetupLiveViewProps["liveWorkflow"];
type Command = LiveWorkflow["finish"];

function reachableStep({
  toolsDirectorySaved,
  toolsInstalled,
  publicationSaved,
  publicationDirty,
}: LiveWorkflow["readiness"]) {
  if (!toolsDirectorySaved) return 0;
  if (!toolsInstalled) return 1;
  return publicationSaved && !publicationDirty ? 3 : 2;
}

function entryStep(
  hash: string,
  persistedStep: number | undefined,
  readiness: LiveWorkflow["readiness"],
) {
  const max = reachableStep(readiness);
  // Without a persisted step, revisit Publication: saved server fields do not
  // establish that the last Publication command finished in this session.
  return boundSetupStep(
    setupStepIndex(hash) ?? persistedStep ?? Math.min(2, max),
    max,
  );
}

/** Drive the wizard from browser entries, readiness facts and command outcomes. */
export function useSetupLiveWorkflow({
  liveWorkflow,
  summary,
  ...content
}: SetupLiveViewProps): SetupScreenLayoutProps {
  const {
    readiness,
    configurationIdentity,
    persistedStep,
    onPersistStep,
    catalogError,
  } = liveWorkflow;
  const location = useHashObservation();
  const [entry, setEntry] = useState(() => {
    const step = entryStep(location.hash, persistedStep, readiness);
    return {
      location,
      step,
      summaryIdentity: step === 3 ? configurationIdentity : undefined,
    };
  });
  const admittedSummary = useRef<{ identity?: string } | undefined>(undefined);
  const active = useRef<{ hash: string } | undefined>(undefined);
  const [feedback, setFeedback] = useState<{
    step: number;
    error?: SetupFeedback;
    checked?: boolean;
  }>();
  const [summaryVersion, setSummaryVersion] = useState(0);

  // Reconcile on hash entry, not when a server read changes readiness during
  // a command. An invalidated Summary proof must surface that command's alert.
  if (location !== entry.location) {
    const step =
      location.hash === entry.location.hash
        ? entry.step
        : entryStep(location.hash, persistedStep, readiness);
    setEntry({
      location,
      step,
      summaryIdentity:
        step !== 3
          ? undefined
          : entry.step === 3
            ? entry.summaryIdentity
            : (admittedSummary.current?.identity ?? configurationIdentity),
    });
    if (feedback && feedback.step !== step) setFeedback(undefined);
  }
  const { step } = entry;
  useEffect(() => {
    if (!isSetupHash(location.hash)) return;
    admittedSummary.current = undefined;
    const canonical = setupStepHref(step);
    if (location.hash !== canonical) replaceHashState(canonical);
    if (persistedStep !== step) onPersistStep(step);
  }, [location, onPersistStep, persistedStep, step]);

  useEffect(() => {
    function invalidate(hash: string) {
      if (active.current && active.current.hash !== hash)
        active.current = undefined;
    }
    function onHashChange(event: HashChangeEvent) {
      invalidate(
        event.newURL ? new URL(event.newURL).hash : window.location.hash,
      );
    }
    function onPopState() {
      invalidate(window.location.hash);
    }
    window.addEventListener("hashchange", onHashChange);
    window.addEventListener("popstate", onPopState);
    return () => {
      active.current = undefined;
      window.removeEventListener("hashchange", onHashChange);
      window.removeEventListener("popstate", onPopState);
    };
  }, []);

  const blocked = readiness.commandPending || readiness.metadataBusy;
  const nextDisabled =
    readiness.platformBlocked ||
    blocked ||
    (step === 1 && readiness.toolsBlocked) ||
    (step >= 2 && !readiness.catalogReady);

  async function run(command: Command) {
    if (!isSetupHash(location.hash) || active.current) return;
    const intent = { hash: location.hash };
    active.current = intent;
    const isCurrent = () =>
      active.current === intent && window.location.hash === intent.hash;
    setFeedback(undefined);
    try {
      const outcome = await command({
        isCurrent,
        summaryIdentity: entry.summaryIdentity,
      });
      if (!isCurrent()) return;
      switch (outcome.kind) {
        case "accepted":
          if (step === 2)
            admittedSummary.current = {
              identity: outcome.configurationIdentity,
            };
          pushHashState(setupStepHref(step + 1));
          break;
        case "catalog-outdated":
          setFeedback({ step: 2, error: outcome.feedback });
          replaceHashState(setupStepHref(2));
          break;
        case "rejected":
          setFeedback({ step, error: outcome.feedback });
          break;
        case "checked":
          setSummaryVersion((version) => version + 1);
          setFeedback({ step, checked: true });
          break;
        // The host publishes accepted completion as startup data. It does not
        // navigate, and this wizard does not leave before the shell is ready.
        case "completed":
        case "ignored":
          break;
      }
    } catch (reason) {
      if (isCurrent())
        setFeedback({ step, error: setupFeedback(reason, "unknownError") });
    } finally {
      if (active.current === intent) active.current = undefined;
    }
  }

  const currentFeedback = feedback?.step === step ? feedback : undefined;
  const error =
    currentFeedback?.error ?? (step === 2 ? catalogError : undefined);
  const copy = setupMessages[content.locale];
  return {
    ...content,
    wizard: {
      step,
      pending: readiness.commandPending,
      error: error ? setupFeedbackText(error, content.locale) : undefined,
      notice: currentFeedback?.checked ? copy.serverStateUpdated : undefined,
      nextDisabled,
      backDisabled: blocked,
      onBack: () => {
        if (blocked || active.current) return;
        setFeedback(undefined);
        pushHashState(setupStepHref(step - 1));
      },
      onNext: () => {
        if (nextDisabled) return;
        const command = [
          liveWorkflow.saveToolsDirectory,
          liveWorkflow.verifyTools,
          liveWorkflow.savePublication,
          liveWorkflow.finish,
        ][step];
        void run(command);
      },
    },
    summary:
      summary && "useModel" in summary
        ? { ...summary, key: `${summary.key ?? ""}:${summaryVersion}` }
        : summary,
    summaryRecheck: {
      label: copy.updateCheck,
      disabled: blocked || readiness.platformBlocked,
      onPress: () => {
        if (!blocked && !readiness.platformBlocked)
          void run(liveWorkflow.recheck);
      },
    },
  };
}
