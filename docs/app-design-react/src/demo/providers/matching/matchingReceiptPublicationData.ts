import type { Locale } from "../../../ui/i18n/types";
import type {
  IncomingFiles,
  IncomingReleases,
  MatchingLinkReceipt,
} from "../incoming/incomingModel";
import type { CatalogArtist } from "../library/catalogData";
import {
  fixturePublicationDestination,
  type PublicationDestination,
} from "../publication/publicationOutput";
import type { ReceiptPublicationData } from "./demoReceiptPublicationTypes";
import {
  type MatchingReceiptPublicationPreview,
  prepareMatchingReceiptPublication,
} from "./matchingReceiptPublication";
import {
  projectReceiptPublicationRow,
  receiptPublicationNotice,
} from "./matchingReceiptPublicationProjection";
import type { MatchingReceiptPublicationQueuePort } from "./matchingReceiptPublicationQueue";

/** Project the receipt and scheduler snapshots; retain exact provider proofs for submission. */
export function readDemoReceiptPublication({
  locale,
  receipt,
  releases,
  files,
  artists,
  savedReceipts,
  destination = fixturePublicationDestination,
  publication,
}: {
  locale: Locale;
  receipt: MatchingLinkReceipt;
  releases: IncomingReleases;
  files: IncomingFiles;
  artists: readonly CatalogArtist[];
  savedReceipts: readonly MatchingLinkReceipt[];
  destination?: PublicationDestination;
  publication?: MatchingReceiptPublicationQueuePort;
}): ReceiptPublicationData {
  const batches =
    publication?.batches.filter((item) => item.receiptId === receipt.id) ?? [];
  const latest = batches.at(-1);
  const pending = new Map<
    string,
    {
      jobId: string;
      running: boolean;
      preview: MatchingReceiptPublicationPreview;
    }
  >();
  const failures = new Map<string, string>();
  const rejected: NonNullable<
    ReceiptPublicationData["outcome"]
  >["rejected"][number][] = [];
  const notice = (code: Parameters<typeof receiptPublicationNotice>[1]) =>
    receiptPublicationNotice(locale, code);
  for (const batch of batches) {
    for (const { trackId, jobId, preview } of batch.entries) {
      if (!jobId) continue;
      const state = publication?.states.get(jobId);
      if (state === "succeeded" || state === "failed") continue;
      pending.set(trackId, { jobId, preview, running: state === "running" });
    }
  }

  let terminal = Boolean(latest);
  for (const entry of latest?.entries ?? []) {
    if (!entry.jobId) {
      rejected.push({
        trackId: entry.trackId,
        message: notice(entry.notice ?? "matchingReceipt.apply.blocked"),
      });
      continue;
    }
    const state = publication?.states.get(entry.jobId);
    if (state === "failed") {
      failures.set(
        entry.trackId,
        notice(
          entry.notice ??
            latest?.results[entry.trackId]?.notice ??
            "matchingReceipt.apply.blocked",
        ),
      );
    } else if (state !== "succeeded") terminal = false;
  }
  return {
    positions: receipt.positions.map(
      ({ trackId, displayedNumber, position, title, sourceIds, included }) => ({
        id: String(trackId),
        label: `${displayedNumber ?? position} · ${title}`,
        initiallyIncluded: included,
        sources: sourceIds.map((id) => ({ id, label: files[id]?.name ?? id })),
      }),
    ),
    pending,
    failures,
    outcome:
      latest && terminal
        ? {
            attempted: latest.entries.length,
            published: latest.entries.length - failures.size - rejected.length,
            failed: [...failures].map(([trackId, message]) => ({
              trackId,
              message,
            })),
            rejected,
          }
        : null,
    readRows: (preview) =>
      preview.rows.map((row) =>
        projectReceiptPublicationRow(row, files, locale),
      ),
    prepare: (positionId, selections) =>
      prepareMatchingReceiptPublication(
        receipt,
        releases,
        files,
        selections,
        destination,
        [...artists],
        { positionId, savedReceipts },
      ),
    submit: publication
      ? (selections, entries) => {
          publication.submit({
            receipt: structuredClone(receipt),
            selections,
            destination: { ...destination },
            artists: [...artists],
            entries: entries.map(({ positionId, preview }) => ({
              positionId,
              preview: structuredClone(preview),
            })),
          });
        }
      : undefined,
  };
}
