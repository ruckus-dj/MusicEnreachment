import { type ComponentProps, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { LibrarySelectionDeletionView } from "./LibrarySelectionDeletionView";
import { LibrarySelectionDockView } from "./LibrarySelectionDockView";
import {
  type LibrarySelectionReviewRow,
  LibrarySelectionReviewView,
} from "./LibrarySelectionReviewView";

export type LibrarySelectionDockModel = {
  locale: "en" | "ru";
  count: number;
  hiddenCount?: number;
  onPreview: () => void;
  onClear: () => void;
  review?: {
    rows: readonly LibrarySelectionReviewRow[];
    onDeselect: (row: LibrarySelectionReviewRow) => void;
  };
  /** Omit unless the host explicitly supports deleting selected publications. */
  deletion?: {
    onOpen: () => void;
    dialog: Omit<ComponentProps<typeof LibrarySelectionDeletionView>, "locale">;
  };
};

/** Mounts the controlled dock and its dialogs outside the route's layout. */
export function LibrarySelectionDockContent({
  locale,
  count,
  hiddenCount,
  onPreview,
  onClear,
  review,
  deletion,
}: LibrarySelectionDockModel) {
  const [reviewOpen, setReviewOpen] = useState(false);
  const reviewTrigger = useRef<HTMLButtonElement>(null);

  if (typeof document === "undefined") return null;
  return createPortal(
    <>
      {count > 0 && (
        <LibrarySelectionDockView
          locale={locale}
          count={count}
          hiddenCount={hiddenCount}
          review={
            review
              ? {
                  triggerRef: reviewTrigger,
                  onOpen: () => setReviewOpen(true),
                }
              : undefined
          }
          onPreview={onPreview}
          onDelete={deletion?.onOpen}
          onClear={onClear}
        />
      )}
      {review && (
        <LibrarySelectionReviewView
          isOpen={reviewOpen}
          triggerRef={reviewTrigger}
          rows={review.rows}
          onClose={() => setReviewOpen(false)}
          onDeselect={review.onDeselect}
        />
      )}
      {deletion && (
        <LibrarySelectionDeletionView locale={locale} {...deletion.dialog} />
      )}
    </>,
    document.body,
  );
}
