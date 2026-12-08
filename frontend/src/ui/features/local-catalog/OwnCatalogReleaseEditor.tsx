import type { Locale } from "../../i18n/types";
import { LocalReleaseCancelDialog } from "../local-release/LocalReleaseCancelDialog";
import { LocalReleaseForm } from "../local-release/LocalReleaseForm";
import {
  LocalReleaseGenreCatalogContent,
  type LocalReleaseGenreCatalogModel,
} from "../local-release/LocalReleaseGenreCatalogOutlet";
import type {
  FindLocalArtists,
  LocalRecordingDraft,
  LocalReleaseArtist,
  LocalReleaseDraft,
  LocalReleaseRecording,
  SaveLocalArtist,
} from "../local-release/localReleaseFormModel";
import { localReleaseMessages } from "../local-release/localReleaseMessages";
import {
  type LocalReleaseFormInitialValues,
  useLocalReleaseForm,
} from "../local-release/useLocalReleaseForm";
import { OwnCatalogEditorShell } from "./OwnCatalogEditorShell";
import {
  type OwnCatalogMessage,
  ownCatalogMessage,
} from "./ownCatalogMessages";

/**
 * Portable Own Catalog release editor. The host supplies only the initial form
 * projection, roster, typed genre catalog, async lookups and save/back actions;
 * the portable tree owns the shell, form and cancel-dialog composition.
 */
export function OwnCatalogReleaseEditor({
  locale,
  initialValues,
  artists,
  recordings,
  findRecordings,
  findArtists,
  saveRecording,
  saveArtist,
  useGenreCatalog,
  onSave,
  onBack,
}: {
  locale: Locale;
  /** Initial form projection; absent for a new release. */
  initialValues?: LocalReleaseFormInitialValues;
  artists: readonly LocalReleaseArtist[];
  recordings: readonly LocalReleaseRecording[];
  findRecordings: (
    query: string,
    signal?: AbortSignal,
  ) => Promise<readonly LocalReleaseRecording[]>;
  findArtists: FindLocalArtists;
  saveRecording: (
    data: LocalRecordingDraft,
  ) => LocalReleaseRecording | Promise<LocalReleaseRecording>;
  saveArtist: SaveLocalArtist;
  useGenreCatalog: () => LocalReleaseGenreCatalogModel;
  onSave: (draft: LocalReleaseDraft) => void | Promise<void>;
  onBack: () => void;
}) {
  const m = (key: OwnCatalogMessage) => ownCatalogMessage(locale, key);
  const copy = localReleaseMessages[locale];
  const form = useLocalReleaseForm({ initialValues, onSave });
  const requestBack = () => {
    if (
      form.savingRelease ||
      form.writingCatalogRecord ||
      form.releaseUncertain
    )
      return;
    if (form.hasDraft()) form.setCancel(true);
    else onBack();
  };
  return (
    <>
      <OwnCatalogEditorShell
        eyebrow={m("eyebrow")}
        title={initialValues ? m("editRelease") : m("createRelease")}
        backLabel={m("back")}
        backDisabled={form.savingRelease || form.writingCatalogRecord}
        onBack={requestBack}
      >
        <LocalReleaseGenreCatalogContent useModel={useGenreCatalog}>
          <LocalReleaseForm
            locale={locale}
            form={form}
            heading={m("recordDetails")}
            suggestedArtist=""
            artists={artists}
            recordings={recordings}
            findRecordings={findRecordings}
            saveRecording={saveRecording}
            findArtists={findArtists}
            saveArtist={saveArtist}
            saveLabel={m("save")}
          />
        </LocalReleaseGenreCatalogContent>
      </OwnCatalogEditorShell>
      <LocalReleaseCancelDialog
        copy={copy}
        isOpen={form.cancel}
        onOpenChange={form.setCancel}
        onDiscard={onBack}
        savedRecordings={form.savedRecordings}
        savedArtists={form.savedArtists}
      />
    </>
  );
}
