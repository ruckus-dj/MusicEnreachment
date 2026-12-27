import { useEffect, useLayoutEffect, useRef, useState } from "react";
import type { ManualReleasePreparationModel } from "./ManualReleasePreparationOutlet";
import { manualReleasePreparationMessage } from "./manualReleasePreparationContract";
import type { ManualSearchSelection } from "./manualSearchContract";
import type { MatchingWorkspaceData } from "./matchingWorkspaceData";

export type MatchingPreparationController = Pick<
  MatchingWorkspaceData,
  "locale" | "prepare"
> & {
  releaseId?: string;
  selectionKey: string;
  disabled: boolean;
  onPrepared: (selection: ManualSearchSelection) => void;
};

export function useMatchingPreparation({
  locale,
  releaseId,
  selectionKey,
  disabled,
  prepare,
  onPrepared,
}: MatchingPreparationController): ManualReleasePreparationModel {
  const [value, setValue] = useState(releaseId ?? "");
  const [pending, setPending] = useState(false);
  const [prepared, setPrepared] = useState(false);
  const [failed, setFailed] = useState(false);
  const target = useRef<object | undefined>(undefined);

  useLayoutEffect(() => {
    target.current = { selectionKey, releaseId, disabled };
    return () => {
      target.current = undefined;
    };
  }, [selectionKey, releaseId, disabled]);

  useEffect(() => {
    if (!releaseId) return;
    setValue(releaseId);
    setPrepared(false);
    setFailed(false);
  }, [releaseId]);

  async function submit() {
    const requested = value.trim();
    if (!requested || pending || disabled) return;
    const origin = target.current;
    const originHash = window.location.hash;
    setPending(true);
    setPrepared(false);
    setFailed(false);
    let selection: ManualSearchSelection | undefined;
    try {
      selection = await prepare({
        value: requested,
        selectedId: requested === releaseId ? releaseId : undefined,
      });
    } catch {
      // Rejected requests and unknown identities share the same feedback.
    }
    if (!target.current) return;
    setPending(false);
    if (target.current !== origin || window.location.hash !== originHash)
      return;
    if (!selection) {
      setFailed(true);
      return;
    }
    setPrepared(true);
    onPrepared(selection);
  }

  return {
    value,
    disabled,
    pending,
    prepared,
    errors: failed
      ? [
          {
            id: "prepare",
            message: manualReleasePreparationMessage(
              locale,
              "releaseNotPrepared",
            ),
          },
        ]
      : [],
    onValueChange: (next) => {
      setValue(next);
      setPrepared(false);
      setFailed(false);
    },
    onPrepare: () => void submit(),
  };
}
