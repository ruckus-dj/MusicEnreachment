import { useState } from "react";
import {
  libraryReleaseText,
  renderLibraryReleaseText,
} from "../../../ui/features/library/libraryReleaseMessages";
import type { ReleaseCoverEditorModel } from "../../../ui/features/library/ReleaseCoverEditorOutlet";
import type {
  ReleaseCoverCandidateChoice,
  ReleaseCoverCandidatesModel,
} from "../../../ui/features/library/ReleaseCoverEditorView";
import { releaseCoverEditorCopy } from "../../../ui/features/library/releaseCoverEditorCopy";
import type { Locale } from "../../../ui/i18n/types";
import { useI18n } from "../demoPreferences";
import { albumCoverSample } from "./albumCoverSamples";

/** One saved or pending cover asset in the browser-only demo. */
export type DemoReleaseCoverAsset = {
  /** Browser file chosen through the upload control. */
  file?: File;
  /** Illustrative sample or provider thumbnail already available by URL. */
  src?: string;
  checksum?: string;
};

/**
 * Saved cover state for one demo release. Files stay browser objects: this
 * demo does not create managed generations, digests, embedded artwork or
 * publication results.
 */
export type DemoReleaseCoverState = {
  selected?: DemoReleaseCoverAsset;
};

export type DemoReleaseCoverEditorModel = {
  source: ReleaseCoverEditorModel;
  selectedImageSrc?: string;
  selectedImageFile?: File;
  selectedImageAlt: string;
};

const emptyState: DemoReleaseCoverState = {};
const roomsAlternative = new URL(
  "./album-cover-samples/rooms-alternative.webp",
  import.meta.url,
).href;

const demoNoticeCopy = {
  en: {
    applied:
      "Cover promoted in this demo preview. No publication, managed file or embedded artwork was changed.",
    retried:
      "Selected cover remains in this demo preview. No publication was retried.",
  },
  ru: {
    applied:
      "Обложка применена в предпросмотре демонстрации. Публикации, управляемые файлы и встроенная обложка не изменены.",
    retried:
      "Выбранная обложка остаётся в предпросмотре демонстрации. Повторное применение публикации не выполнялось.",
  },
} as const;

type DemoCoverNotice = "saved" | "applied" | "retried";

function noticeText(locale: Locale, notice: DemoCoverNotice): string {
  switch (notice) {
    case "saved":
      return renderLibraryReleaseText(locale, libraryReleaseText("coverSaved"));
    case "applied":
      return demoNoticeCopy[locale].applied;
    case "retried":
      return demoNoticeCopy[locale].retried;
  }
}

/**
 * Demo host controller for the portable release cover dialog. Choosing a
 * browser File only arms Upload; Upload previews the File in this dialog.
 * Apply is the only action that persists a selection to the demo host.
 */
export function useReleaseCoverEditorDemoModel({
  releaseId,
  state,
  onChange,
}: {
  releaseId: string;
  state?: DemoReleaseCoverState;
  onChange?: (state: DemoReleaseCoverState) => void;
}): DemoReleaseCoverEditorModel {
  const { locale } = useI18n();
  const [localState, setLocalState] =
    useState<DemoReleaseCoverState>(emptyState);
  const [draft, setDraft] = useState<{
    releaseId: string;
    asset: DemoReleaseCoverAsset;
  }>();
  const [notice, setNotice] = useState<DemoCoverNotice>();
  const current = onChange ? (state ?? emptyState) : localState;
  const pending = draft?.releaseId === releaseId ? draft.asset : undefined;
  const sampleSrc = albumCoverSample(releaseId);
  const selectedSrc =
    current.selected?.src ?? (current.selected?.file ? undefined : sampleSrc);
  const candidateId = `demo-cover:${releaseId}:front`;
  const candidateItems: ReleaseCoverCandidateChoice[] = sampleSrc
    ? [
        {
          id: candidateId,
          front: true,
          back: false,
          types: ["Front"],
          comment: "",
          thumbnailSrc: sampleSrc,
        },
      ]
    : [];
  if (releaseId === "rooms") {
    candidateItems.push({
      id: `${candidateId}:alternate`,
      front: true,
      back: false,
      types: ["Front"],
      comment: locale === "ru" ? "Другой вариант" : "Alternate artwork",
      thumbnailSrc: roomsAlternative,
    });
  }

  const commit = (next: DemoReleaseCoverState) => {
    if (onChange) onChange(next);
    else setLocalState(next);
  };

  const candidates: ReleaseCoverCandidatesModel = {
    status: "loaded",
    items: candidateItems,
    stagedId: candidateItems.find((item) => item.thumbnailSrc === pending?.src)
      ?.id,
    disabled: false,
    onReveal: () => undefined,
    onRetry: () => undefined,
    onSelect: (id) => {
      const item = candidateItems.find((candidate) => candidate.id === id);
      if (!item) return;
      setDraft({ releaseId, asset: { src: item.thumbnailSrc } });
      setNotice(undefined);
    },
  };

  const stageUpload = (file: File) => {
    if (file.type !== "image/png" && file.type !== "image/jpeg") return;
    setDraft({ releaseId, asset: { file } });
    setNotice("saved");
  };

  const apply = () => {
    if (!pending) return;
    commit({ selected: pending });
    setDraft(undefined);
    setNotice("applied");
  };

  const retry = () => {
    if (!current.selected) return;
    setNotice("retried");
  };

  const dismiss = () => {
    setDraft(undefined);
    setNotice(undefined);
  };

  const model: ReleaseCoverEditorModel = {
    releaseId,
    selected:
      selectedSrc || current.selected?.file
        ? {
            imageSrc: selectedSrc,
            file: current.selected?.file,
            checksum: current.selected?.checksum,
          }
        : undefined,
    pending: pending
      ? {
          imageSrc: pending.src,
          file: pending.file,
          checksum: pending.checksum,
        }
      : undefined,
    busy: false,
    applyDisabled: !pending,
    retryDisabled: !current.selected,
    stageUpload,
    onApply: apply,
    onRetry: retry,
    onDismiss: dismiss,
    candidates,
    notice: notice ? noticeText(locale, notice) : undefined,
  };

  return {
    source: model,
    selectedImageSrc: selectedSrc,
    selectedImageFile: current.selected?.file,
    selectedImageAlt: releaseCoverEditorCopy[locale].selectedCoverAlt,
  };
}
