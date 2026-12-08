export type MetadataEditorFocusRequest =
  | { kind: "restore-action"; fallback?: "editor" }
  | { kind: "invalid-field"; key: string }
  | { kind: "invalid-contributor"; rowKey: string }
  | { kind: "contributor"; rowKey: string; control: "name" | "role" };

const hiddenSelector = "[hidden], [inert], [aria-hidden='true']";

export function applyMetadataEditorFocus(
  editor: HTMLElement,
  actions: HTMLElement | null,
  contributorPrefix: string,
  request: MetadataEditorFocusRequest,
) {
  if (!editor.isConnected || editor.closest(hiddenSelector)) return;
  if (request.kind === "restore-action") {
    if (!actions || actions.closest(hiddenSelector)) return;
    const button = actions.querySelector("button");
    if (button && !button.matches(":disabled, [aria-disabled='true']")) {
      button.focus();
    } else if (request.fallback === "editor") {
      editor.focus();
    }
    return;
  }

  const target =
    request.kind === "invalid-field"
      ? findMetadataField(editor, request.key)
      : editor.ownerDocument.getElementById(
          `${contributorPrefix}-${request.rowKey}-${request.kind === "contributor" ? request.control : "name"}`,
        );
  if (!target || !editor.contains(target) || target.closest(hiddenSelector))
    return;
  if (request.kind !== "contributor") {
    let ancestor = target.parentElement;
    while (ancestor && ancestor !== editor) {
      if (ancestor instanceof HTMLDetailsElement) ancestor.open = true;
      ancestor = ancestor.parentElement;
    }
  }
  target.focus();
}

function findMetadataField(editor: HTMLElement, key: string) {
  const candidates = [
    ...editor.querySelectorAll<HTMLElement>("[data-metadata-keys]"),
  ].filter((node) => {
    return node.getAttribute("data-metadata-keys")?.split(",").includes(key);
  });
  return (
    candidates.find((node) => node.matches("input, select, textarea")) ??
    candidates[0]
  );
}
