import { useEffect, useState } from "react";
import {
  pushHashState,
  replaceHashState,
  useHashLocation,
} from "../../app/hashLocation";
import {
  isSetupHash,
  setupStepHref,
  setupStepIndex,
  setupSteps,
} from "./setupStepRoute";

export function boundSetupStep(
  requested: number,
  readyStep = setupSteps.length - 1,
) {
  return Math.max(0, Math.min(requested, readyStep));
}

type SetupStepNavigation = {
  /** Tab-local hint used only to initialize the step. */
  persistedStep?: number;
  /** When supplied, own the setup step hash and clamp it to live readiness. */
  readyStep?: number;
  onPersistStep?: (step: number) => void;
};

/** Keeps local navigation and route reconciliation out of the data provider. */
export function useSetupStepNavigation({
  persistedStep = 0,
  readyStep,
  onPersistStep,
}: SetupStepNavigation) {
  const hash = useHashLocation();
  const routeStep = setupStepIndex(hash);
  const [localStep, setLocalStep] = useState(() =>
    boundSetupStep(persistedStep),
  );
  const routed = readyStep !== undefined;
  const step = routed
    ? boundSetupStep(routeStep ?? persistedStep, readyStep)
    : localStep;

  useEffect(() => {
    if (!routed || !isSetupHash(hash)) return;
    if (step !== routeStep) replaceHashState(setupStepHref(step));
    if (step !== persistedStep) onPersistStep?.(step);
  }, [hash, onPersistStep, persistedStep, routed, routeStep, step]);

  function navigate(next: number) {
    if (routed) pushHashState(setupStepHref(next));
    else {
      setLocalStep(next);
      onPersistStep?.(next);
    }
  }

  return { step, navigate };
}
