import { useCallback, useEffect, useRef, useState } from "react";
import { focusView } from "../../components/useViewFocus";
import {
  GenreMetadataEditorView,
  type GenreMetadataEditorViewProps,
} from "./GenreMetadataEditorView";
import type {
  LibraryModelReader,
  LibraryModelSource,
} from "./libraryModelSource";

type Draft = Pick<GenreMetadataEditorViewProps, "draft" | "draftState">;
type SaveResult = { saved: true } | { saved: false; error?: string };
export type GenreMetadataEditorContext = {
  /** Read synchronously when deciding whether newer metadata can be installed. */
  isDraftDirty: () => boolean;
  editing: boolean;
};

export type GenreMetadataEditorModel = Pick<
  GenreMetadataEditorViewProps,
  | "owner"
  | "locale"
  | "selected"
  | "savedState"
  | "loadingSaved"
  | "readError"
  | "refreshConflict"
  | "providerGenreBaseline"
  | "picker"
> & {
  onSave: (draft: Draft) => SaveResult | Promise<SaveResult>;
  onDiscardDraft?: () => void;
};
export type GenreMetadataEditorSource = LibraryModelSource<
  GenreMetadataEditorModel,
  [GenreMetadataEditorContext]
>;

function EditGenres({
  useModel,
}: Pick<
  LibraryModelReader<GenreMetadataEditorModel, [GenreMetadataEditorContext]>,
  "useModel"
>) {
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);
  const dirty = useRef(false);
  const pending = useRef(false);
  const card = useRef<HTMLElement>(null);
  const restoreFocus = useRef(false);
  const isDraftDirty = useCallback(() => dirty.current, []);
  const model = useModel({ isDraftDirty, editing });

  useEffect(() => {
    if (editing)
      focusView(
        card.current?.querySelector<HTMLButtonElement>("[data-genre-add]"),
      );
  }, [editing]);
  const canEdit = Boolean(
    model && !model.loadingSaved && !model.readError && !model.refreshConflict,
  );
  useEffect(() => {
    if (editing || !canEdit || !restoreFocus.current) return;
    restoreFocus.current = false;
    const section = card.current;
    if (!section) return;
    const { activeElement, body } = section.ownerDocument;
    if (activeElement === body || section.contains(activeElement))
      focusView(
        section.querySelector<HTMLButtonElement>(
          '[data-genre-editor-action="edit"]',
        ),
      );
  }, [canEdit, editing]);

  if (!model) return null;
  const saved = { draft: model.selected, draftState: model.savedState };
  const current = draft ?? saved;

  function close() {
    dirty.current = false;
    setDraft(null);
    setEditing(false);
    setSaveError(null);
    restoreFocus.current = true;
  }

  function change(next: Draft) {
    if (pending.current) return;
    dirty.current = true;
    setDraft(next);
  }

  async function save(onSave: GenreMetadataEditorModel["onSave"]) {
    if (pending.current || !draft) return;
    pending.current = true;
    setSaving(true);
    setSaveError(null);
    try {
      const result = await onSave(draft);
      if (result.saved) close();
      else setSaveError(result.error ?? "");
    } catch {
      // The command can fail without a host-specific detail. Keep the draft
      // and use the same localized failure message.
      setSaveError("");
    } finally {
      pending.current = false;
      setSaving(false);
    }
  }

  return (
    <GenreMetadataEditorView
      {...model}
      {...current}
      editing={editing}
      draftDirty={draft !== null}
      saving={saving}
      saveError={saveError}
      card={card}
      onChange={(next) =>
        change({
          draft: next,
          draftState: next.length ? "value" : "explicit_empty",
        })
      }
      onClear={() => change({ draft: [], draftState: "explicit_empty" })}
      onInherit={() => change({ draft: [], draftState: "absent" })}
      onEditOrSave={() => {
        if (editing) void save(model.onSave);
        else setEditing(true);
      }}
      onCancel={() => {
        if (pending.current) return;
        close();
        model.onDiscardDraft?.();
      }}
    />
  );
}

export function GenreMetadataEditorOutlet({
  source,
}: {
  source: GenreMetadataEditorSource;
}) {
  return "useModel" in source ? (
    <EditGenres key={source.key} useModel={source.useModel} />
  ) : (
    <EditGenres useModel={() => source} />
  );
}
