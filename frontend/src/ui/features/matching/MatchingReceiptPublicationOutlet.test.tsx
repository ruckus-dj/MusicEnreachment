import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { PublicationPreviewDetailsState } from "../library/PublicationPreviewDetailsView";
import {
  MatchingReceiptPublicationOutlet,
  type MatchingReceiptPublicationRequest,
  type MatchingReceiptPublicationSource,
} from "./MatchingReceiptPublicationOutlet";

const details: PublicationPreviewDetailsState = {
  loading: false,
  error: "",
  admittedOperationID: "",
  admissionUncertain: false,
  inspection: {
    workflow: "matching_receipt",
    sourceCandidates: [],
    selectedChoice: null,
    needsExplicitChoice: false,
    sourceChoiceDisabled: false,
  },
};

const first = { id: "first", label: "01.flac" };
const second = { id: "second", label: "02.flac" };

it("sends the included scope and exact choices to the receipt data actor", () => {
  const prepare = vi.fn<(request: MatchingReceiptPublicationRequest) => void>();
  const discardPreview = vi.fn();
  function outlet(sources: readonly (typeof first)[], locked = false) {
    const source: MatchingReceiptPublicationSource = {
      key: "receipt",
      positions: [
        { id: "first", sources },
        { id: "second", sources: [second], initiallyIncluded: false },
      ],
      useData: (request) => ({
        positions: [
          { id: "first", label: "First", status: { kind: "not-prepared" } },
          { id: "second", label: "Second", status: { kind: "not-prepared" } },
        ],
        locks: locked
          ? { first: { inclusion: true, source: true, sourceId: first.id } }
          : {},
        canPrepare: true,
        onPrepare: () => prepare(request),
        inspectPosition: () => ({ kind: "publication", details }),
        discardPreview,
      }),
    };
    return (
      <MatchingReceiptPublicationOutlet
        source={source}
        locale="en"
        releaseTitle="Release"
        onBack={() => {}}
      />
    );
  }
  const { rerender } = render(outlet([first, second]));
  const includeFirst = screen.getByRole("checkbox", {
    name: "Include position: First",
  });
  const includeSecond = screen.getByRole("checkbox", {
    name: "Include position: Second",
  });
  const prepareButton = screen.getByRole("button", { name: "Prepare preview" });
  expect(includeFirst).toBeChecked();
  expect(includeSecond).not.toBeChecked();

  fireEvent.click(screen.getByRole("radio", { name: second.label }));
  fireEvent.click(includeSecond);
  fireEvent.click(prepareButton);
  expect(prepare).toHaveBeenLastCalledWith({
    included: new Set(["first", "second"]),
    sourceIds: { first: second.id, second: second.id },
  });
  expect(discardPreview).toHaveBeenCalledWith("first");

  rerender(outlet([first, second], true));
  expect(includeFirst).toBeDisabled();
  expect(screen.getByRole("radio", { name: first.label })).toBeChecked();
  expect(screen.getByRole("radio", { name: second.label })).toBeDisabled();
  fireEvent.click(prepareButton);
  expect(prepare.mock.lastCall?.[0].sourceIds.first).toBe(second.id);

  rerender(outlet([first, second]));
  fireEvent.click(screen.getByRole("radio", { name: first.label }));
  fireEvent.click(screen.getByRole("radio", { name: "No file selected" }));
  rerender(outlet([first]));
  fireEvent.click(prepareButton);
  expect(prepare.mock.lastCall?.[0].sourceIds.first).toBeNull();
});
