import type { SetupToolKind } from "./SetupToolCardsView";
import type { SetupFeedback } from "./setupMessages";
import type { SetupReadiness } from "./setupStepValidation";

export type SetupInstallPlan = Readonly<{
  kind: SetupToolKind;
  release: string;
  executables: readonly string[];
  conflicts: readonly string[];
  targets?: readonly string[] | null;
  token: string;
}>;

export type SetupInstallOutcome =
  | { kind: "started" | "unavailable" | "missingPath" }
  | { kind: "conflicts"; plan: SetupInstallPlan }
  | { kind: "rejected"; feedback: SetupFeedback };

export type SetupConfirmInstallOutcome =
  | { kind: "started" | "unavailable" }
  | { kind: "rejected"; feedback: SetupFeedback };

export type SetupDownload = {
  id: string;
  kind: SetupToolKind;
  release: string;
  status: "queued" | "running" | "succeeded" | "failed";
  phase?: "download" | "extract";
  percent?: number;
};

export type SetupWorkflow = {
  readiness: SetupReadiness;
  /** Persisted hint, not the current screen or a navigation callback. */
  persistedStep?: number;
  onPersistStep?: (step: number) => void;
  /** A standalone embedded wizard does not write setup step hashes. */
  routed?: boolean;
  saveToolsDirectory: () => boolean;
  savePublication: () => boolean;
  finish: () => boolean;
  resetLrclibDraft: () => void;
  /** Host-specific copy (for example, a simulated summary). */
  summaryHelp?: string;
  summaryCheckedNotice?: string;
};

export type SetupLiveCommandContext = {
  /** False once the wizard leaves the entry that started the command. */
  isCurrent: () => boolean;
  /** The MusicBrainz identity shown when the current Summary was entered. */
  summaryIdentity?: string;
};

export type SetupLiveOutcome =
  | { kind: "accepted"; configurationIdentity?: string }
  | { kind: "ignored" | "completed" | "checked" }
  | { kind: "rejected" | "catalog-outdated"; feedback: SetupFeedback };

type SetupLiveCommand = (
  context: SetupLiveCommandContext,
) => Promise<SetupLiveOutcome>;

export type SetupLiveWorkflow = {
  persistedStep?: number;
  onPersistStep: (step: number) => void;
  readiness: {
    toolsDirectorySaved: boolean;
    toolsInstalled: boolean;
    publicationSaved: boolean;
    publicationDirty: boolean;
    platformBlocked: boolean;
    toolsBlocked: boolean;
    metadataBusy: boolean;
    catalogReady: boolean;
    commandPending: boolean;
  };
  configurationIdentity?: string;
  catalogError?: SetupFeedback;
  saveToolsDirectory: SetupLiveCommand;
  verifyTools: SetupLiveCommand;
  savePublication: SetupLiveCommand;
  finish: SetupLiveCommand;
  recheck: SetupLiveCommand;
};
