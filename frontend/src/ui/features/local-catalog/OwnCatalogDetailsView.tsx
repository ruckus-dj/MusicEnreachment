import { Button } from "react-aria-components";
import type { Locale } from "../../i18n/types";
import { formatLocalDuration } from "../local-release/localReleaseFormModel";
import { muted, panel, primary, rows } from "../local-release/localReleaseUi";
import { OwnCatalogEditorShell } from "./OwnCatalogEditorShell";
import {
  type OwnCatalogMessage,
  ownCatalogMessage,
} from "./ownCatalogMessages";

export type OwnCatalogRecordFact = {
  kind:
    | "providerKey"
    | "name"
    | "sortName"
    | "relatedReleases"
    | "recordingArtists"
    | "duration"
    | "explicit"
    | "isrc"
    | "recordingUsedIn"
    | "releaseGroup"
    | "releaseTitle"
    | "releaseArtists"
    | "primaryType"
    | "secondaryTypes"
    | "language"
    | "script"
    | "releaseDate"
    | "country"
    | "format"
    | "label"
    | "catalogNumber"
    | "disambiguation"
    | "genres"
    | "tags";
  value?: string | null;
};
type RecordTrack = {
  id: string;
  number: string;
  title?: string;
  provider?: string;
  durationMs?: string | number | null;
};

export type OwnCatalogDetailsViewProps = {
  locale: Locale;
  /** Omit when there is no record snapshot. An empty record title shows a dash. */
  title?: string;
  onBack: () => void;
  onEdit?: () => void;
  body:
    | { kind: "loading" }
    | {
        kind: "error";
        message?: string;
        onRetry: () => void;
      }
    | {
        kind: "record";
        facts: readonly OwnCatalogRecordFact[];
        tracks?: readonly RecordTrack[];
      }
    | null;
};

export function OwnCatalogDetailsView({
  locale,
  title,
  onBack,
  onEdit,
  body,
}: OwnCatalogDetailsViewProps) {
  const m = (key: OwnCatalogMessage) => ownCatalogMessage(locale, key);
  return (
    <OwnCatalogEditorShell
      eyebrow={m("currentDataNoHistory")}
      title={title === undefined ? m("recordDetails") : title || "—"}
      backLabel={m("back")}
      onBack={onBack}
      actions={
        onEdit ? (
          <Button className={primary} onPress={onEdit}>
            {m("edit")}
          </Button>
        ) : undefined
      }
    >
      {body?.kind === "loading" && (
        <p className={muted} role="status">
          {m("loading")}
        </p>
      )}
      {body?.kind === "error" && (
        <div className="grid justify-items-start gap-2">
          <p
            className="m-0 text-xs font-medium text-[var(--error)]"
            role="alert"
          >
            {body.message || m("detailLoadError")}
          </p>
          <Button className={primary} onPress={body.onRetry}>
            {m("retry")}
          </Button>
        </div>
      )}
      {body?.kind === "record" && (
        <section className={`${panel} grid gap-3`}>
          <dl className="m-0 grid grid-cols-[repeat(auto-fit,minmax(180px,1fr))] gap-x-3">
            {body.facts.map((fact) => (
              <div
                key={fact.kind}
                className="border-b border-[var(--line)] py-[9px]"
              >
                <dt className="text-[var(--muted)]">{m(fact.kind)}</dt>
                <dd className="m-0 wrap-anywhere">
                  {fact.value ||
                    (fact.kind === "relatedReleases"
                      ? m("noLinkedReleases")
                      : "—")}
                </dd>
              </div>
            ))}
          </dl>
          {body.tracks && (
            <div>
              <div className="flex flex-wrap items-center justify-between gap-2 border-b border-[var(--line)] pb-2">
                <h2 className="m-0 text-base font-semibold">
                  {m("tracklist")}
                </h2>
                <small className={muted}>{m("positions")}</small>
              </div>
              {body.tracks.length ? (
                <ol className={`${rows} mt-2`}>
                  {body.tracks.map((track) => (
                    <li
                      key={track.id}
                      className="flex min-w-0 items-baseline gap-2 py-2"
                    >
                      <span className="w-6 shrink-0 text-right text-xs text-[var(--muted)] tabular-nums">
                        {track.number}.
                      </span>
                      <div className="min-w-0">
                        <strong>
                          {track.title ?? m("recordingNotSelected")}
                        </strong>
                        <p className={muted}>
                          {[
                            track.provider,
                            formatLocalDuration(track.durationMs),
                          ]
                            .filter(Boolean)
                            .join(" · ")}
                        </p>
                      </div>
                    </li>
                  ))}
                </ol>
              ) : (
                <p className={muted}>{m("noPositions")}</p>
              )}
            </div>
          )}
        </section>
      )}
    </OwnCatalogEditorShell>
  );
}
