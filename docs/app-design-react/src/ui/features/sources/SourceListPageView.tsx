import { type ComponentProps, useRef, useState } from "react";
import { navigateHash } from "../../app/hashLocation";
import { useViewFocus } from "../../components/useViewFocus";
import {
  SourceCleanupOutlet,
  type SourceCleanupSource,
} from "./SourceCleanupOutlet";
import { SourceListHeadingView } from "./SourceListHeadingView";
import {
  SourceNoticeView,
  SourcePageFeedbackView,
} from "./SourcePageFeedbackView";
import {
  type SourceRegistrationCommands,
  SourceRegistrationView,
  sourceRegistrationMessages,
  useSourceRegistrationFocus,
} from "./SourceRegistrationView";
import { sourcePublicationsNote } from "./SourceRootDetailView";
import { SourceRootList } from "./SourceRootList";
import type { SourceWriteNotice } from "./sourceRootCommands";
import { sourceDetailHref } from "./sourcesRoute";

/** Structured provider feedback, or a demo-only persistent status notice. */
export type SourceListPageFeedback =
  | ComponentProps<typeof SourcePageFeedbackView>
  | string;

export type SourceListPageViewProps = {
  locale: "en" | "ru";
  ariaBusy?: boolean;
  registration?: SourceRegistrationCommands;
  feedback?: SourceListPageFeedback;
  rows: ComponentProps<typeof SourceRootList>["rows"];
  listState?: ComponentProps<typeof SourceRootList>["state"];
  onScan: (id: string) => void;
  listDisabled?: boolean;
  loaded: boolean;
  cleanup?: SourceCleanupSource;
};

// One list-page order for the prototype and the application: heading,
// registration, feedback, the loaded table, and guarded cleanup.
// Adapters supply typed models and handlers. A cleanup reader mounts only
// while the loaded list owns the page.
export function SourceListPageView({
  locale,
  ariaBusy,
  registration,
  feedback,
  rows,
  listState,
  onScan,
  listDisabled,
  loaded,
  cleanup,
  notice,
  onRegistered,
}: SourceListPageViewProps & {
  notice?: string;
  onRegistered?: (notice?: SourceWriteNotice) => void;
}) {
  const heading = useRef<HTMLHeadingElement>(null);
  useViewFocus(heading, true);
  const [adding, setAdding] = useState(false);
  const { triggerId, restoreOnClose } = useSourceRegistrationFocus(adding);

  return (
    <section
      aria-labelledby="sources-title"
      aria-busy={ariaBusy || undefined}
      className="mx-auto grid w-full min-w-0 max-w-[1200px] gap-5"
    >
      <SourceListHeadingView
        locale={locale}
        headingRef={heading}
        registration={
          registration && !adding
            ? { id: triggerId, onPress: () => setAdding(true) }
            : undefined
        }
      />
      {registration && adding && (
        <SourceRegistrationView
          commands={registration}
          locale={locale}
          onCancel={() => {
            restoreOnClose();
            setAdding(false);
          }}
          onRegistered={(id, notice) => {
            setAdding(false);
            onRegistered?.(notice);
            navigateHash(sourceDetailHref(id));
          }}
        />
      )}
      {notice && <SourceNoticeView message={notice} />}
      {typeof feedback === "string" ? (
        <SourceNoticeView message={feedback} />
      ) : (
        feedback && <SourcePageFeedbackView {...feedback} />
      )}
      {loaded && (
        <p className="m-0 text-sm text-[var(--muted)]">
          {sourceRegistrationMessages[locale].sourceTableHelp}
        </p>
      )}
      <fieldset disabled={listDisabled} className="m-0 min-w-0 border-0 p-0">
        <SourceRootList
          rows={rows}
          locale={locale}
          state={listState}
          onScan={onScan}
        />
      </fieldset>
      {loaded && cleanup && <SourceCleanupOutlet source={cleanup} />}
      {loaded && (
        <p className="m-0 text-sm text-[var(--muted)]">
          {sourcePublicationsNote[locale]}
        </p>
      )}
    </section>
  );
}
