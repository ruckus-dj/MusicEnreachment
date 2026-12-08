export type SetupReadiness = {
  platformBlocked: boolean;
  pathChecked: boolean;
  toolsDirectory: string;
  toolsDirectoryValid: boolean;
  toolsDirectoryCommitted: boolean;
  toolsReady: boolean;
  outputSelected: boolean;
  outputValid: boolean;
  outputChecked: boolean;
  formatSelected: boolean;
  providerSelected: boolean;
  selfHosted: boolean;
  providerValid: boolean;
  providerVerified: boolean;
  catalogReady: boolean;
  publicationDirty: boolean;
};

/** View-facing readiness. These checks do not create or replace host proof. */
export function setupStepValidation({
  platformBlocked,
  pathChecked,
  toolsDirectory,
  toolsDirectoryValid,
  toolsDirectoryCommitted,
  toolsReady,
  outputSelected,
  outputValid,
  outputChecked,
  formatSelected,
  providerSelected,
  selfHosted,
  providerValid,
  providerVerified,
  catalogReady,
  publicationDirty,
}: SetupReadiness) {
  const publicationReady =
    outputSelected &&
    formatSelected &&
    outputChecked &&
    providerValid &&
    providerVerified;
  const summaryReady =
    pathChecked && toolsReady && publicationReady && catalogReady;
  const readyStep =
    platformBlocked || !toolsDirectoryCommitted
      ? 0
      : !toolsReady
        ? 1
        : publicationReady && catalogReady && !publicationDirty
          ? 3
          : 2;

  function nextDisabled(step: number) {
    if (platformBlocked) return true;
    if (step === 0) return false;
    if (step === 1) return !toolsReady;
    if (step === 2)
      return !(
        outputSelected &&
        providerSelected &&
        formatSelected &&
        providerVerified &&
        catalogReady
      );
    return !summaryReady;
  }

  function nextIssue(step: number) {
    if (step === 0 && !toolsDirectoryValid)
      return toolsDirectory ? "missingPath" : "toolsDirectoryRequired";
    if (step === 1 && !toolsReady) return "missingTools";
    if (step === 2) {
      if (!providerValid && selfHosted) return "invalidProvider";
      if (!outputValid || !providerValid || !formatSelected)
        return "missingPublication";
      if (!providerVerified) return "musicBrainzUnavailable";
      if (!catalogReady) return "missingGenres";
    }
    if (step > 2) {
      if (!catalogReady) return "missingGenres";
      if (!summaryReady || !outputValid) return "staleMove";
    }
  }

  return {
    readyStep,
    nextDisabled,
    nextIssue,
    publicationReady,
    summaryHealthy: !platformBlocked && summaryReady && outputValid,
  };
}
