import { useState } from "react";
import type {
  DemoPublicationMode,
  DemoPublicationRow,
} from "./libraryPublicationDemo";

export type ReleasePublicationPreparedFor = {
  mode: DemoPublicationMode;
  signature: string;
};

export type ReleasePublicationPreviewState = {
  mode: DemoPublicationMode;
  selectedPositionId: string;
  prepared: ReadonlyMap<string, DemoPublicationRow>;
  preparedFor: ReleasePublicationPreparedFor | null;
  onModeChange: (mode: DemoPublicationMode) => void;
  onSelectPosition: (positionId: string) => void;
  onPrepared: (
    rows: readonly DemoPublicationRow[],
    mode: DemoPublicationMode,
    signature: string,
  ) => void;
};

const emptyPrepared = new Map<string, DemoPublicationRow>();

type PreviewState = Pick<
  ReleasePublicationPreviewState,
  "mode" | "selectedPositionId" | "prepared" | "preparedFor"
>;

const initialPreviewState = (): PreviewState => ({
  mode: "ordinary",
  selectedPositionId: "",
  prepared: emptyPrepared,
  preparedFor: null,
});

/**
 * Host-owned preview state for one release. It stays mounted while the release
 * overview is retained, so closing and reopening the selection dialog keeps
 * the mode and prepared snapshot. A prepared snapshot is reused only for the
 * exact selected position IDs and mode it was produced for.
 */
export function useReleasePublicationPreviewState(
  releaseId: string,
): ReleasePublicationPreviewState {
  const [state, setState] = useState<PreviewState>(initialPreviewState);
  const [stateReleaseId, setStateReleaseId] = useState(releaseId);
  if (stateReleaseId !== releaseId) {
    setStateReleaseId(releaseId);
    setState(initialPreviewState());
  }
  return {
    ...state,
    onModeChange: (mode) =>
      setState((current) => ({
        ...current,
        mode,
        prepared: emptyPrepared,
        preparedFor: null,
      })),
    onSelectPosition: (selectedPositionId) =>
      setState((current) => ({ ...current, selectedPositionId })),
    onPrepared: (rows, mode, signature) =>
      setState((current) => ({
        ...current,
        prepared: new Map(rows.map((row) => [row.position_id, row])),
        preparedFor: { mode, signature },
      })),
  };
}
