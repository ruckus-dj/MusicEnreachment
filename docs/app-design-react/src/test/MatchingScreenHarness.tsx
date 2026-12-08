import { useState } from "react";
import { useDemoMatchingData } from "../demo/providers/matching/useDemoMatchingData";
import { IncomingWorkspaceView } from "../ui/features/incoming/IncomingWorkspaceView";
import type { ManualSearchSelection } from "../ui/features/matching/manualSearchContract";
import { useMatchingWorkspace } from "../ui/features/matching/useMatchingWorkspace";

/** Drive the portable controller with a local route harness instead of browser history. */
export function MatchingScreenHarness({
  releaseId,
  localReleaseId,
  ...props
}: Parameters<typeof useDemoMatchingData>[0] & {
  releaseId?: string;
  localReleaseId?: string;
}) {
  const [selection, select] = useState<ManualSearchSelection>();
  const data = useDemoMatchingData(props);
  const matching = useMatchingWorkspace({
    data,
    releaseId: selection
      ? selection.provider === "MusicBrainz"
        ? selection.id
        : undefined
      : releaseId,
    localReleaseId: selection
      ? selection.provider === "Local"
        ? selection.id
        : undefined
      : localReleaseId,
    onSelect: select,
  });
  return <IncomingWorkspaceView matching={matching} />;
}
