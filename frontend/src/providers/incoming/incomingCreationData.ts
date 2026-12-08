import { useRef } from "react";
import type {
  IncomingCreationEditorData,
  IncomingCreationSelection,
} from "../../ui/features/incoming/IncomingCreationOutlet";
import { useIncomingLocalReleaseCreation } from "../local-release/IncomingLocalReleaseCreation";

type CatalogEditorInputs = Omit<
  Parameters<typeof useIncomingLocalReleaseCreation>[0],
  "onSelect" | "onCancel"
>;

/** Adapt the catalog editor's command acknowledgements to portable outcomes. */
export function useIncomingCreationEditorData(
  inputs: CatalogEditorInputs,
): IncomingCreationEditorData {
  const accepted = useRef<IncomingCreationSelection>(undefined);
  const {
    locale: _locale,
    onCancel: _onCancel,
    onUseRelease,
    onSave,
    ...editor
  } = useIncomingLocalReleaseCreation({
    ...inputs,
    onCancel: () => undefined,
    onSelect: (id, kind) => {
      accepted.current = { kind: kind === "local" ? "local" : "prepare", id };
    },
  });
  function takeAccepted() {
    const result = accepted.current;
    accepted.current = undefined;
    return result;
  }

  return {
    editor,
    useRelease: (id) => {
      accepted.current = undefined;
      onUseRelease(id);
      return takeAccepted();
    },
    saveRelease: async (draft) => {
      accepted.current = undefined;
      await onSave(draft);
      const result = takeAccepted();
      return result?.kind === "local" ? result.id : undefined;
    },
  };
}
