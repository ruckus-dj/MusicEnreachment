import { createContext, type ReactNode, useContext, useState } from "react";
import { Dialog, Modal, ModalOverlay } from "react-aria-components";
import type { Locale } from "../../i18n/types";
import { LibraryEditionArtwork } from "./LibraryEditionArtwork";
import type {
  LibraryModelReader,
  LibraryModelSource,
} from "./libraryModelSource";
import {
  ReleaseCoverEditorView,
  type ReleaseCoverEditorViewProps,
} from "./ReleaseCoverEditorView";
import { releaseCoverEditorCopy } from "./releaseCoverEditorCopy";

/** Release cover presentation data; the portable shell supplies the frame. */
export type ReleaseCoverEditorModel = Omit<
  ReleaseCoverEditorViewProps,
  "locale" | "releaseTitle" | "onCancel"
> & {
  /** Discard host-owned preview state when the dialog is dismissed. */
  onDismiss?: () => void;
};

/** Dialog-only additions supplied by the portable release shell. */
type ReleaseCoverEditorDialogProps = {
  locale: Locale;
  releaseTitle: string;
};

export type ReleaseCoverEditorSource =
  LibraryModelSource<ReleaseCoverEditorModel>;

const ReleaseCoverEditorModelContext =
  createContext<ReleaseCoverEditorModel | null>(null);

type ReleaseCoverEditorOpenState = {
  isOpen: boolean;
  setOpen: (open: boolean) => void;
};

const ReleaseCoverEditorOpenContext =
  createContext<ReleaseCoverEditorOpenState | null>(null);

function CoverEditorModelProvider({
  model,
  children,
}: {
  model: ReleaseCoverEditorModel | null;
  children: ReactNode;
}) {
  return (
    <ReleaseCoverEditorModelContext.Provider value={model}>
      {children}
    </ReleaseCoverEditorModelContext.Provider>
  );
}

function ReadCoverEditor({
  useModel,
  children,
}: Pick<LibraryModelReader<ReleaseCoverEditorModel>, "useModel"> & {
  children: ReactNode;
}) {
  const model = useModel();
  return (
    <CoverEditorModelProvider model={model}>
      {children}
    </CoverEditorModelProvider>
  );
}

function PencilIcon({ className }: { className?: string }) {
  return (
    <svg
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.75"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      focusable="false"
      className={className}
    >
      <path d="m4 20 4.4-1 10.1-10.1a2.12 2.12 0 0 0-3-3L5.4 16 4 20Z" />
      <path d="m13.5 7.5 3 3" />
    </svg>
  );
}

/**
 * The cover tile itself becomes the editor trigger. The pencil stays visible
 * for coarse pointers and appears on hover or keyboard focus otherwise.
 */
export function ReleaseCoverEditorTrigger({
  locale,
  title,
  palette,
  artwork,
  size = "compact",
  fit = "cover",
}: {
  locale: Locale;
  title: string;
  palette?: string;
  artwork: { imageSrc?: string; imageFile?: File; imageAlt?: string };
  size?: "feature" | "compact";
  fit?: "cover" | "contain";
}) {
  const model = useContext(ReleaseCoverEditorModelContext);
  const openState = useContext(ReleaseCoverEditorOpenContext);
  const text = releaseCoverEditorCopy[locale];
  const image = (
    <LibraryEditionArtwork
      title={title}
      palette={palette}
      imageSrc={artwork.imageSrc}
      imageFile={artwork.imageFile}
      imageAlt={artwork.imageAlt}
      size={size}
      fit={fit}
    />
  );
  if (!model || !openState) return image;
  return (
    <button
      type="button"
      className="group relative flex-none cursor-pointer rounded-lg focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:outline-offset-2"
      aria-label={`${text.changeCover}: ${title}`}
      aria-haspopup="dialog"
      onClick={() => openState.setOpen(true)}
    >
      {image}
      <span
        aria-hidden="true"
        className="pointer-events-none absolute inset-0 grid place-items-center rounded-lg bg-[rgb(0_0_0/0.34)] opacity-0 transition-opacity motion-safe:duration-150 group-hover:opacity-100 group-focus-visible:opacity-100 pointer-coarse:opacity-100"
      >
        <span className="grid size-9 place-items-center rounded-full border border-[var(--line)] bg-[var(--surface)] text-[var(--ink)] shadow-[0_2px_8px_rgb(0_0_0/0.28)]">
          <PencilIcon className="size-4" />
        </span>
      </span>
    </button>
  );
}

/** Accessible cover dialog shared by every configured cover host. */
export function ReleaseCoverEditorDialog({
  locale,
  releaseTitle,
}: ReleaseCoverEditorDialogProps) {
  const model = useContext(ReleaseCoverEditorModelContext);
  const openState = useContext(ReleaseCoverEditorOpenContext);
  if (!model || !openState) return null;
  const text = releaseCoverEditorCopy[locale];
  const { onDismiss, ...viewModel } = model;
  const dismiss = () => {
    onDismiss?.();
    openState.setOpen(false);
  };
  return (
    <ModalOverlay
      isOpen={openState.isOpen}
      onOpenChange={(open) => {
        if (open) openState.setOpen(true);
        else dismiss();
      }}
      isDismissable={!model.busy}
      isKeyboardDismissDisabled={model.busy}
      className="fixed inset-0 z-50 grid place-items-start justify-center overflow-y-auto bg-[rgb(0_0_0/0.5)] p-3 sm:place-items-center sm:p-6"
    >
      <Modal className="max-h-[min(88dvh,900px)] w-full max-w-3xl overflow-y-auto rounded-[var(--radius)] border border-[var(--line)] bg-[var(--surface)] p-0 text-[var(--ink)] shadow-[0_24px_64px_rgb(0_0_0/0.26)]">
        <Dialog
          aria-label={`${text.title}: ${releaseTitle}`}
          className="min-w-0 outline-none"
        >
          <ReleaseCoverEditorView
            {...viewModel}
            locale={locale}
            releaseTitle={releaseTitle}
            onCancel={dismiss}
          />
        </Dialog>
      </Modal>
    </ModalOverlay>
  );
}

/**
 * Resolves the cover model around the whole release composition so
 * the header trigger and the dialog share one cover model and one open state.
 */
export function ReleaseCoverEditorOutlet({
  source,
  children,
}: {
  source: ReleaseCoverEditorSource;
  children: ReactNode;
}) {
  const [isOpen, setOpen] = useState(false);
  const content = (
    <ReleaseCoverEditorOpenContext.Provider value={{ isOpen, setOpen }}>
      {children}
    </ReleaseCoverEditorOpenContext.Provider>
  );
  if ("useModel" in source)
    return (
      <ReadCoverEditor key={source.key} useModel={source.useModel}>
        {content}
      </ReadCoverEditor>
    );
  return (
    <CoverEditorModelProvider model={source}>
      {content}
    </CoverEditorModelProvider>
  );
}
