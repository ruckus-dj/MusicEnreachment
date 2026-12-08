import type { ComponentProps, ReactNode } from "react";
import { OwnCatalogArtistEditor } from "./OwnCatalogArtistEditor";
import { OwnCatalogDetailsView } from "./OwnCatalogDetailsView";
import { OwnCatalogList, type OwnCatalogListProps } from "./OwnCatalogList";
import { OwnCatalogRecordingEditor } from "./OwnCatalogRecordingEditor";
import { OwnCatalogReleaseEditor } from "./OwnCatalogReleaseEditor";
import { ownCatalogMessage } from "./ownCatalogMessages";

/**
 * Host-ready data for the portable release actor: roster, initial projection,
 * typed genre catalog and actions only.
 */
export type LocalCatalogReleaseEditorActor = Omit<
  ComponentProps<typeof OwnCatalogReleaseEditor>,
  "locale"
>;

/**
 * Host-ready data for the portable artist actor: initial draft, typed genre
 * catalog and save/back actions only.
 */
export type LocalCatalogArtistEditorActor = Omit<
  ComponentProps<typeof OwnCatalogArtistEditor>,
  "locale"
>;

/**
 * Host-ready data for the portable recording actor: initial draft, artist
 * lookup actions, typed genre catalog and save/back actions only.
 */
export type LocalCatalogRecordingEditorActor = Omit<
  ComponentProps<typeof OwnCatalogRecordingEditor>,
  "locale"
>;

/**
 * Model and commands for one independent editor.
 */
export type LocalCatalogEditorSlot =
  | { kind: "releases"; actor: LocalCatalogReleaseEditorActor }
  | { kind: "recordings"; actor: LocalCatalogRecordingEditorActor }
  | { kind: "artists"; actor: LocalCatalogArtistEditorActor };

export type LocalCatalogScreenViewProps = {
  list: OwnCatalogListProps;
  notice?: {
    kind: "created" | "updated";
    /** Optional host-specific context about where the changes are kept. */
    description?: string;
  } | null;
  details: Omit<ComponentProps<typeof OwnCatalogDetailsView>, "locale"> | null;
  editor: LocalCatalogEditorSlot | null;
};

/**
 * Presentational composition for the route controller's list, details and
 * editor branches. The host supplies data and commands through the adapter.
 */
export function LocalCatalogScreenView({
  list,
  notice,
  details,
  editor,
}: LocalCatalogScreenViewProps) {
  const shell = (content: ReactNode) => (
    <section className="min-w-0">
      {content}
      {notice ? (
        <p className="mt-3 text-sm text-[var(--ink)]" role="status">
          {ownCatalogMessage(list.locale, notice.kind)}
          {notice.description ? ` ${notice.description}` : null}
        </p>
      ) : null}
    </section>
  );
  if (details) {
    return shell(<OwnCatalogDetailsView locale={list.locale} {...details} />);
  }
  if (editor?.kind === "releases") {
    return shell(
      <OwnCatalogReleaseEditor locale={list.locale} {...editor.actor} />,
    );
  }
  if (editor?.kind === "recordings") {
    return shell(
      <OwnCatalogRecordingEditor locale={list.locale} {...editor.actor} />,
    );
  }
  if (editor?.kind === "artists") {
    return shell(
      <OwnCatalogArtistEditor locale={list.locale} {...editor.actor} />,
    );
  }
  return shell(<OwnCatalogList {...list} />);
}
