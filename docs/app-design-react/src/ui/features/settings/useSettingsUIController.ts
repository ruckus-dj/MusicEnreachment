import { type Key, useEffect, useLayoutEffect, useRef, useState } from "react";
import { navigateHash, useHashObservation } from "../../app/hashLocation";
import {
  requestSettingsFocus,
  resolveSettingsFocusTarget,
  type SettingsFocusField,
  settingsTargetTab,
} from "./settingsFocus";
import {
  isSettingsTabID,
  type SettingsTabID,
  settingsTabFromHash,
  settingsTabHash,
} from "./settingsRoute";

/** A new object represents a new attempt, including repeated invalid saves. */
export type SettingsFieldFocusRequest = { field: SettingsFocusField };

type Review = "install" | "move" | "outputReset";

export function useSettingsUIController({
  fieldFocus,
  loadError,
  feedback,
  catalogError,
  moveError,
  leave,
  conflict,
  install,
  move,
  outputReset,
  reviewBusy,
}: {
  fieldFocus?: SettingsFieldFocusRequest;
  loadError?: string;
  feedback?: string;
  catalogError?: string;
  moveError?: string;
  leave: boolean;
  conflict: boolean;
  install: boolean;
  move: boolean;
  outputReset: boolean;
  reviewBusy: boolean;
}) {
  const observation = useHashObservation();
  const [optimistic, setOptimistic] = useState<{
    tab: SettingsTabID;
    observation: typeof observation;
  }>();
  const selectedKey =
    optimistic?.observation === observation
      ? optimistic.tab
      : settingsTabFromHash(observation.hash);
  const selectTab = (key: Key) => {
    if (typeof key !== "string" || !isSettingsTabID(key)) return;
    setOptimistic({ tab: key, observation });
    navigateHash(settingsTabHash(key));
  };

  const heading = useRef<HTMLHeadingElement>(null);
  const loadAlert = useRef<HTMLParagraphElement>(null);
  const feedbackAlert = useRef<HTMLParagraphElement>(null);
  const catalogAlert = useRef<HTMLParagraphElement>(null);
  const moveAlert = useRef<HTMLParagraphElement>(null);
  const leaveDialog = useRef<HTMLDialogElement>(null);
  const openers = useRef<Partial<Record<Review, HTMLElement>>>({});
  const mountedReviews = useRef<Partial<Record<Review, HTMLElement>>>({});
  const handledFieldFocus = useRef<SettingsFieldFocusRequest>(undefined);

  const captureOpener = (review: Review, trigger: Element | null) => {
    openers.current[review] =
      trigger instanceof HTMLElement ? trigger : undefined;
  };

  useEffect(() => {
    requestSettingsFocus(heading.current);
  }, []);
  useEffect(() => {
    if (loadError) requestSettingsFocus(loadAlert.current);
  }, [loadError]);
  useEffect(() => {
    if (feedback && !install && !move)
      requestSettingsFocus(feedbackAlert.current);
  }, [feedback, install, move]);
  useEffect(() => {
    if (catalogError) requestSettingsFocus(catalogAlert.current);
  }, [catalogError]);
  useLayoutEffect(() => {
    if (moveError && selectedKey === "tools" && !leave)
      requestSettingsFocus(moveAlert.current);
  }, [moveError, selectedKey, leave]);

  useLayoutEffect(() => {
    const reviews = { install, move, outputReset };
    for (const review of ["install", "move", "outputReset"] as const) {
      if (reviews[review]) {
        mountedReviews.current[review] ??= openers.current[review];
        continue;
      }
      const opener = mountedReviews.current[review];
      if (!opener || conflict || install || move || outputReset || reviewBusy)
        continue;
      if (opener.isConnected) {
        const tab = settingsTargetTab(opener);
        if (isSettingsTabID(tab) && tab !== selectedKey) {
          setOptimistic({ tab, observation });
          navigateHash(settingsTabHash(tab));
          continue;
        }
        requestSettingsFocus(opener);
      }
      delete mountedReviews.current[review];
      delete openers.current[review];
    }
  }, [
    conflict,
    install,
    move,
    observation,
    outputReset,
    reviewBusy,
    selectedKey,
  ]);

  const modalOpen = leave || conflict || install || move || outputReset;
  useLayoutEffect(() => {
    if (!fieldFocus || fieldFocus === handledFieldFocus.current || modalOpen)
      return;
    const target = resolveSettingsFocusTarget(fieldFocus.field);
    if (!target) return;
    const tab = settingsTargetTab(target);
    if (isSettingsTabID(tab) && tab !== selectedKey) {
      setOptimistic({ tab, observation });
      navigateHash(settingsTabHash(tab));
      return;
    }
    handledFieldFocus.current = fieldFocus;
    requestSettingsFocus(target);
  }, [fieldFocus, modalOpen, observation, selectedKey]);

  return {
    selectedKey,
    selectTab,
    heading,
    loadAlert,
    feedbackAlert,
    catalogAlert,
    moveAlert,
    leaveDialog,
    captureOpener,
  };
}
