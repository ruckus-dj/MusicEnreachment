import type { OutputResetFeedback } from "./SettingsOutputResetDialog";
import type { SettingsFocusField } from "./settingsFocus";
import { settingsMessages } from "./settingsFormMessages";
import {
  type SettingsMessageKey,
  type SettingsMessageValues,
  settingsMessage,
} from "./settingsMessages";

export type SettingsLocalizedFeedback =
  | string
  | { key: SettingsMessageKey; values?: SettingsMessageValues };

export function localizeSettingsFeedback(
  locale: "en" | "ru",
  feedback: SettingsLocalizedFeedback,
) {
  return typeof feedback === "string"
    ? feedback
    : settingsMessage(locale, feedback.key, feedback.values);
}

export type SettingsGuardedSaveOutcome = {
  status:
    | "saved"
    | "invalid"
    | "confirmation_pending"
    | "conflict"
    | "uncertain"
    | "failed";
  message?: SettingsLocalizedFeedback;
  field?: SettingsFocusField;
};

/** Result of work that continued after a save requested confirmation. */
export type SettingsGuardedSaveEvent = {
  attemptId: number;
  outcome: SettingsGuardedSaveOutcome;
};

export type SettingsGuardedNavigation = {
  dirty: () => boolean;
  fallbackField?: SettingsFocusField;
  onAttemptChange: (attemptId?: number) => void;
  keepDraft: () => boolean;
  discardDraft: () => boolean;
  save: (attemptId: number) => Promise<SettingsGuardedSaveOutcome>;
  subscribe: (
    listener: (event: SettingsGuardedSaveEvent) => void,
  ) => () => void;
};

type InstallPreflight = {
  release: string;
  targets: readonly string[];
  conflicts: readonly string[];
};
type MovePreflight = {
  sourceDirectory: string;
  destinationDirectory: string;
  removeOld: boolean;
  managedCount: number;
  conflicts: readonly string[];
};

/** The provider issues and checks the receipt; the view only round-trips it. */
export type SettingsReview = { receipt: object } & (
  | { kind: "install"; preflight: InstallPreflight }
  | { kind: "move"; preflight: MovePreflight }
  | { kind: "outputReset" }
  | {
      kind: "conflict";
      values?: { saved: string; draft: string };
      replacement?: { group: SettingsConflictGroup; value: string };
    }
);

export type SettingsReviewEvent =
  | { type: "review"; review: SettingsReview }
  | { type: "invalidate"; kind: SettingsReview["kind"] }
  | { type: "invalid"; field: SettingsFocusField }
  | {
      type: "feedback";
      receipt: SettingsReview["receipt"];
      feedback?: SettingsLocalizedFeedback | { kind: "running" };
    };

export type SettingsReviewSource = {
  /** Receives review and validation outcomes from commands that settle later. */
  subscribe: (listener: (event: SettingsReviewEvent) => void) => () => void;
  confirm: (receipt: SettingsReview["receipt"]) => void;
  abandon: (receipt: SettingsReview["receipt"]) => void;
};

export type SettingsActionResult =
  // biome-ignore lint/suspicious/noConfusingVoidType: existing commands may return void.
  | void
  | { kind: "review"; review: SettingsReview }
  | { kind: "invalid"; field: SettingsFocusField }
  | { kind: "pending" }
  | { kind: "staleConflict"; group: SettingsConflictGroup }
  | {
      kind: "outputBlocked";
      reason: "running" | "staleOutput" | "pathOverlap";
    };

export type SettingsNoticeCode =
  | "saved"
  | "staleMove"
  | "staleInstall"
  | "invalidPath"
  | "conflicts"
  | "invalidProvider"
  | "providerSaved"
  | "backgroundLoadSaved"
  | "musicBrainzChecked"
  | "invalidTemplate"
  | "staleOutput"
  | "staleSettings"
  | "busy"
  | "pathOverlap";

export function settingsNoticeText(
  locale: "en" | "ru",
  code: SettingsNoticeCode,
) {
  if (code === "backgroundLoadSaved" || code === "musicBrainzChecked")
    return settingsMessage(locale, code);
  return settingsMessages[locale][code];
}

export function outputBlockedFeedback(
  locale: "en" | "ru",
  reason: Extract<SettingsActionResult, { kind: "outputBlocked" }>["reason"],
): OutputResetFeedback {
  return reason === "running"
    ? { kind: "running" }
    : { kind: "error", detail: settingsNoticeText(locale, reason) };
}

export type SettingsDraftSaveResult =
  | { kind: "saved" }
  | { kind: "blocked"; reason?: SettingsNoticeCode }
  | {
      kind: "invalid";
      field: SettingsFocusField;
      reason?: Parameters<typeof settingsMessage>[1];
    }
  | Extract<SettingsActionResult, { kind: "review" }>;

export type SettingsDraftNavigation = {
  dirty: boolean;
  hasConflicts: boolean;
  storageUnavailable: boolean;
  discard: () => void;
  save: () => SettingsDraftSaveResult;
};

export type SettingsConflictGroup =
  | "concurrency"
  | "matchingThreshold"
  | "localSearchInterval"
  | "musicBrainzSearchInterval"
  | "publicationTemplate"
  | "workDirectory"
  | "outputDirectory"
  | "toolsDirectory"
  | "musicBrainz"
  | "backgroundLoad";

const conflictGroupLabelKeys = {
  concurrency: "conflictConcurrency",
  matchingThreshold: "conflictMatchingThreshold",
  localSearchInterval: "conflictLocalSearchInterval",
  musicBrainzSearchInterval: "conflictMusicBrainzSearchInterval",
  publicationTemplate: "conflictTemplate",
  workDirectory: "conflictWorkDirectory",
  outputDirectory: "conflictOutputDirectory",
  toolsDirectory: "conflictToolsDirectory",
  musicBrainz: "conflictMusicBrainz",
  backgroundLoad: "conflictBackgroundLoad",
} as const satisfies Record<SettingsConflictGroup, SettingsMessageKey>;

export function settingsConflictLabel(
  locale: "en" | "ru",
  group: SettingsConflictGroup,
) {
  return settingsMessage(locale, conflictGroupLabelKeys[group]);
}

export type SettingsDraftConflict = {
  group: SettingsConflictGroup;
  savedRevision: string;
  savedValue: string;
  inactiveProviderDraft?: boolean;
  disabled?: boolean;
  generation?: number;
  takeSaved: () => void;
};
