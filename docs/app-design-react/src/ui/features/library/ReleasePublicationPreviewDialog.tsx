import { type ComponentProps, useState } from "react";
import {
  Dialog,
  DialogTrigger,
  Heading,
  Modal,
  ModalOverlay,
} from "react-aria-components";
import { AppButton } from "../../components/AppButton";
import type { Locale } from "../../i18n/types";
import {
  type AggregateInspectorPresentation,
  AggregatePublicationPreviewView,
  type AggregatePublicationPreviewViewProps,
} from "./AggregatePublicationPreviewView";

export type ReleasePublicationPreviewModel = Omit<
  AggregatePublicationPreviewViewProps,
  | "locale"
  | "inlineInspector"
  | "hideHeading"
  | "title"
  | "headingRef"
  | "inspectPosition"
> & {
  inspectPosition: (
    positionId: string,
  ) => Exclude<AggregateInspectorPresentation, { kind: "summary" }>;
};

export type ReleasePublicationPreviewSource = {
  key: string;
  useModel: () => ReleasePublicationPreviewModel;
};

function ReleasePublicationPreviewContent({
  locale,
  useModel,
  inspection,
}: {
  locale: Locale;
  useModel: ReleasePublicationPreviewSource["useModel"];
  inspection: ComponentProps<
    typeof AggregatePublicationPreviewView
  >["inspection"];
}) {
  const model = useModel();
  return (
    <AggregatePublicationPreviewView
      {...model}
      locale={locale}
      inspection={inspection}
      inlineInspector
      hideHeading
    />
  );
}

const copy = {
  en: {
    title: "Publication preview",
    close: "Close",
    count: (count: string) => `${count} selected`,
  },
  ru: {
    title: "Предпросмотр публикации",
    close: "Закрыть",
    count: (count: string) => `Выбрано: ${count}`,
  },
} as const;

export function ReleasePublicationPreviewDialog({
  locale,
  count,
  source,
}: {
  locale: Locale;
  count: number;
  source?: ReleasePublicationPreviewSource;
}) {
  // Keep the inspected row when closing the dialog, clearing the selection,
  // or visiting a position of this edition without mounting the preview model.
  const [inspection, setInspection] = useState({
    key: source?.key,
    positionId: "",
  });
  if (source && source.key !== inspection.key)
    setInspection({ key: source.key, positionId: "" });
  if (!source || !count) return null;
  const text = copy[locale];
  const selected = new Intl.NumberFormat(locale).format(count);

  return (
    <DialogTrigger>
      <div className="pointer-events-none fixed inset-x-3 bottom-[max(0.75rem,env(safe-area-inset-bottom))] z-30 flex justify-end sm:inset-x-6 sm:bottom-6">
        <AppButton
          variant="primary"
          className="pointer-events-auto min-h-11 max-w-full flex-wrap gap-2 shadow-[0_4px_12px_rgb(0_0_0/0.16)] data-[focus-visible]:outline-2 data-[focus-visible]:outline-[var(--accent)] data-[focus-visible]:outline-offset-2"
          aria-label={`${text.title}, ${text.count(selected)}`}
        >
          {text.title}
          <span
            className="rounded-full bg-current/15 px-2 text-xs tabular-nums"
            aria-hidden="true"
          >
            {selected}
          </span>
        </AppButton>
      </div>
      <ModalOverlay className="fixed inset-0 z-50 grid place-items-center bg-[rgb(0_0_0/0.5)] p-3 sm:p-6">
        <Modal className="w-full max-w-4xl">
          <Dialog className="max-h-[92dvh] w-full overflow-y-auto rounded-[var(--radius)] border border-[var(--line)] bg-[var(--surface)] text-[var(--ink)] outline-none">
            <header className="sticky top-0 z-10 flex min-w-0 flex-wrap items-center justify-between gap-2 border-b border-[var(--line)] bg-[var(--surface)] px-4 py-3 sm:px-6">
              <div className="grid min-w-0 gap-1">
                <Heading
                  slot="title"
                  className="m-0 text-lg font-semibold wrap-anywhere"
                >
                  {text.title}
                </Heading>
                <p className="m-0 text-sm text-[var(--muted)]">
                  {text.count(selected)}
                </p>
              </div>
              <AppButton slot="close" variant="secondary">
                {text.close}
              </AppButton>
            </header>
            <div className="min-w-0 p-4 sm:p-6">
              <ReleasePublicationPreviewContent
                key={source.key}
                locale={locale}
                useModel={source.useModel}
                inspection={{
                  positionId: inspection.positionId,
                  onSelect: (positionId) =>
                    setInspection({ key: source.key, positionId }),
                }}
              />
            </div>
          </Dialog>
        </Modal>
      </ModalOverlay>
    </DialogTrigger>
  );
}
