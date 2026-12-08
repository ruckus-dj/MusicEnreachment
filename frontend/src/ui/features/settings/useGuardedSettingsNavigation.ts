import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import {
  type HashAttempt,
  navigateHash,
  registerHashNavigationGuard,
  resolveHashNavigation,
  useHashLocation,
} from "../../app/hashLocation";
import {
  requestSettingsFocus,
  resolveSettingsFocusTarget,
  settingsDialogIsOpen,
  settingsFocusedControl,
  settingsNavigationSaveControl,
  settingsTargetTab,
} from "./settingsFocus";
import type {
  SettingsGuardedNavigation,
  SettingsGuardedSaveOutcome,
  SettingsLocalizedFeedback,
} from "./settingsInteractions";
import type { SettingsMessageKey } from "./settingsMessages";
import {
  isSettingsTabID,
  parseSettingsRoute,
  settingsTabFromHash,
  settingsTabHash,
} from "./settingsRoute";

const saveMessages = {
  saved: "saveLeaveNewChanges",
  invalid: "saveLeaveInvalid",
  confirmation_pending: "saveLeaveConfirmation",
  conflict: "saveLeaveConflict",
  uncertain: "saveLeaveUncertain",
  failed: "saveLeaveFailed",
} as const satisfies Record<
  SettingsGuardedSaveOutcome["status"],
  SettingsMessageKey
>;

export function useGuardedSettingsNavigation(
  model: SettingsGuardedNavigation | undefined,
) {
  const hash = useHashLocation();
  const source = useRef(model);
  source.current = model;
  const enabled = !!model;
  const [attempt, setAttempt] = useState<HashAttempt>();
  const [feedback, setFeedback] = useState<SettingsLocalizedFeedback>();
  const currentAttempt = useRef<HashAttempt>(undefined);
  const capturedAnchor = useRef<HTMLAnchorElement | null>(null);
  const returnFocus = useRef<HTMLElement | null>(null);
  const editedControl = useRef<HTMLElement | null>(null);
  const restoreFocus = useRef(false);
  const tabFocusTarget = useRef<HTMLElement | null>(null);

  const resolve = useCallback(
    (candidate: HashAttempt, resolution: "stay" | "leave") => {
      if (currentAttempt.current?.id !== candidate.id) return false;
      const resolved = resolveHashNavigation(candidate.id, resolution);
      if (
        !resolved &&
        (resolution !== "stay" ||
          currentAttempt.current?.id !== candidate.id ||
          window.location.hash !== candidate.from)
      )
        return false;
      restoreFocus.current = resolution === "stay";
      currentAttempt.current = undefined;
      source.current?.onAttemptChange(undefined);
      setAttempt(undefined);
      setFeedback(undefined);
      return true;
    },
    [],
  );

  const applySaveOutcome = useCallback(
    (
      attemptId: number,
      outcome: SettingsGuardedSaveOutcome,
      deferred: boolean,
    ) => {
      const candidate = currentAttempt.current;
      if (candidate?.id !== attemptId) return;
      if (outcome.field)
        editedControl.current =
          resolveSettingsFocusTarget(outcome.field) ?? editedControl.current;
      if (outcome.status === "saved") {
        if (!source.current?.dirty()) resolve(candidate, "leave");
        else if (!deferred) setFeedback({ key: saveMessages.saved });
        return;
      }
      setFeedback(outcome.message || { key: saveMessages[outcome.status] });
    },
    [resolve],
  );
  const subscribe = model?.subscribe;
  useLayoutEffect(
    () =>
      subscribe?.(({ attemptId, outcome }) =>
        applySaveOutcome(attemptId, outcome, true),
      ),
    [subscribe, applySaveOutcome],
  );

  useLayoutEffect(() => {
    if (attempt) return;
    if (restoreFocus.current) {
      restoreFocus.current = false;
      tabFocusTarget.current = settingsDialogIsOpen()
        ? null
        : ([returnFocus.current, editedControl.current].find(
            (candidate) => candidate?.isConnected,
          ) ?? null);
      returnFocus.current = null;
      editedControl.current = null;
    }
    const target = tabFocusTarget.current;
    if (!target) return;
    const tab = settingsTargetTab(target);
    if (
      target.isConnected &&
      isSettingsTabID(tab) &&
      tab !== settingsTabFromHash(hash)
    ) {
      navigateHash(settingsTabHash(tab));
      return;
    }
    tabFocusTarget.current = null;
    if (target.isConnected) requestSettingsFocus(target);
  }, [attempt, hash]);

  useLayoutEffect(() => {
    if (!enabled) return;
    const installedModel = source.current;
    const captureAnchor = (event: MouseEvent) => {
      capturedAnchor.current = null;
      if (
        event.defaultPrevented ||
        event.button !== 0 ||
        event.ctrlKey ||
        event.altKey ||
        event.metaKey ||
        event.shiftKey ||
        !(event.target instanceof Element)
      )
        return;
      const anchor = event.target.closest<HTMLAnchorElement>("a[href]");
      if (
        !anchor ||
        anchor.hasAttribute("download") ||
        (anchor.target && anchor.target.toLowerCase() !== "_self")
      )
        return;
      const destination = new URL(anchor.href, window.location.href);
      const current = new URL(window.location.href);
      if (
        destination.origin !== current.origin ||
        destination.pathname !== current.pathname ||
        destination.search !== current.search ||
        !destination.hash ||
        destination.hash === current.hash
      )
        return;
      capturedAnchor.current = anchor;
      queueMicrotask(() => {
        if (capturedAnchor.current === anchor) capturedAnchor.current = null;
      });
    };
    window.addEventListener("click", captureAnchor, true);
    const unregister = registerHashNavigationGuard({
      shouldBlock: (destination) =>
        !parseSettingsRoute(destination) && !!source.current?.dirty(),
      onBlocked: (blocked) => {
        const anchor = capturedAnchor.current;
        const field = source.current?.fallbackField;
        capturedAnchor.current = null;
        returnFocus.current =
          anchor?.isConnected &&
          new URL(anchor.href, window.location.href).hash === blocked.to
            ? anchor
            : null;
        const dialog = settingsNavigationSaveControl(
          document.documentElement,
        )?.closest("dialog");
        editedControl.current =
          settingsFocusedControl(dialog) ??
          (field ? resolveSettingsFocusTarget(field) : null);
        currentAttempt.current = blocked;
        source.current?.onAttemptChange(blocked.id);
        setFeedback(undefined);
        setAttempt(blocked);
      },
    });
    return () => {
      window.removeEventListener("click", captureAnchor, true);
      unregister();
      currentAttempt.current = undefined;
      (source.current ?? installedModel)?.onAttemptChange(undefined);
    };
  }, [enabled]);

  useEffect(() => {
    if (!enabled) return;
    const beforeUnload = (event: BeforeUnloadEvent) => {
      if (!source.current?.dirty()) return;
      event.preventDefault();
      event.returnValue = "";
    };
    window.addEventListener("beforeunload", beforeUnload);
    return () => window.removeEventListener("beforeunload", beforeUnload);
  }, [enabled]);

  return {
    attempt,
    feedback,
    stay: () => attempt && resolve(attempt, "stay"),
    keepDraft: () => {
      const model = source.current;
      if (!model || !attempt || currentAttempt.current?.id !== attempt.id)
        return;
      if (model.keepDraft()) resolve(attempt, "leave");
      else if (currentAttempt.current?.id === attempt.id)
        setFeedback({ key: "errorSavingDraft" });
    },
    discardDraft: () => {
      const model = source.current;
      if (!model || !attempt || currentAttempt.current?.id !== attempt.id)
        return;
      if (!model.discardDraft()) {
        if (currentAttempt.current?.id === attempt.id)
          setFeedback({ key: "errorDiscardingDraft" });
        return;
      }
      // Discard only clears storage. If the browser no longer owns this
      // destination, restore the still-live draft before returning.
      if (!resolve(attempt, "leave")) model.keepDraft();
    },
    save: () => {
      const model = source.current;
      if (!model || !attempt || currentAttempt.current?.id !== attempt.id)
        return;
      setFeedback(undefined);
      void model.save(attempt.id).then((outcome) => {
        applySaveOutcome(attempt.id, outcome, false);
      });
    },
  };
}
