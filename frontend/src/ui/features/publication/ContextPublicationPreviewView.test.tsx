import {
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { useState } from "react";
import { describe, expect, it, vi } from "vitest";
import type { PublicationPreviewDetailsState } from "../library/PublicationPreviewDetailsView";
import { ContextPublicationPreviewView } from "./ContextPublicationPreviewView";

const details: PublicationPreviewDetailsState = {
  error: "",
  loading: false,
  admittedOperationID: "",
  admissionUncertain: false,
  inspection: {
    workflow: "retained_same_path",
    sourceCandidates: [],
    selectedChoice: null,
    needsExplicitChoice: false,
    sourceChoiceDisabled: true,
    preview: {
      confirmation_capability: { status: "ready" },
      current_comparison: {
        audio_status: "matches",
        cover_status: "matches",
        current_components: ["/srv/music/01.mka"],
        tag_differences: [],
      },
      desired_tags: { TITLE: ["Carrier"] },
      resolved_path: "/srv/music/01.mka",
      selected_source: { codec: "FLAC", path: "/inbox/01.flac" },
    },
  },
};

function Harness({
  state = details,
  sourceGroupName = "test-source",
  admissionRevision,
  requestPreview = () => {},
  discardPreview = () => {},
}: {
  state?: PublicationPreviewDetailsState;
  sourceGroupName?: string;
  admissionRevision?: string;
  requestPreview?: (workflow: string) => void;
  discardPreview?: () => void;
}) {
  const [mounted, setMounted] = useState(true);
  return (
    <section aria-labelledby="publication-title">
      <h2 id="publication-title">Publication</h2>
      {mounted && (
        <ContextPublicationPreviewView
          locale="en"
          details={state}
          reason="Selected metadata and audio will be updated"
          sourceGroupName={sourceGroupName}
          workflowControl={{
            disabled: false,
            mode: "ordinary",
            namePrefix: "test",
            onChange: () => {},
            onModeChange: () => {},
            workflow: "retained_same_path",
          }}
          confirmControl={{
            disabled: false,
            label: "publish",
            onConfirm: () => setMounted(false),
          }}
          dialogControl={{
            admissionRevision,
            requestPreview,
            discardPreview,
          }}
        />
      )}
    </section>
  );
}

function openRepublish() {
  fireEvent.click(screen.getByRole("button", { name: "Prepare republish" }));
}

describe("ContextPublicationPreviewView dialog", () => {
  it("counts cover changes reported by the current comparison", () => {
    render(
      <Harness
        state={{
          ...details,
          inspection: {
            ...details.inspection,
            preview: {
              ...details.inspection.preview,
              current_comparison: {
                audio_status: "matches",
                cover_status: "differs",
                lyrics_status: "matches",
                tag_differences: [],
              },
            },
          },
        }}
      />,
    );
    openRepublish();
    expect(screen.getByText("1 tag or asset difference.")).toBeVisible();
    expect(
      screen.queryByText("No tag or asset changes."),
    ).not.toBeInTheDocument();
  });

  it("shows pending cover preparation instead of an absent cover", () => {
    render(
      <Harness
        state={{
          ...details,
          inspection: {
            ...details.inspection,
            workflow: "first",
            preview: {
              cover_plan: {
                authority_mode: "automatic",
                authority_revision: 1,
                derivation: "pending",
              },
            },
          },
        }}
      />,
    );
    openRepublish();
    screen
      .getByText("Technical and tag details", { selector: "summary" })
      .click();
    expect(
      screen.getByText(
        /Cover preparation: The selected cover is still being prepared/,
      ),
    ).toBeVisible();
    expect(
      screen.queryByText("No cover is selected for this publication."),
    ).not.toBeInTheDocument();
  });

  it("focuses the Publication region when confirming removes the opener", async () => {
    render(<Harness />);
    openRepublish();
    const dialog = await screen.findByRole("dialog", { name: "Republish" });
    fireEvent.click(
      within(dialog).getByRole("button", { name: "Publish again" }),
    );
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    await waitFor(() =>
      expect(screen.getByRole("region", { name: "Publication" })).toHaveFocus(),
    );
  });

  it("owns the chosen action and closes on dismiss, scope changes, and admission", () => {
    const requestPreview = vi.fn();
    const discardPreview = vi.fn();
    const { rerender } = render(
      <Harness
        requestPreview={requestPreview}
        discardPreview={discardPreview}
      />,
    );
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

    fireEvent.click(
      screen.getByRole("button", { name: "Compare with current" }),
    );
    const compare = screen.getByRole("dialog", {
      name: "Comparison with the current publication",
    });
    expect(requestPreview).toHaveBeenLastCalledWith("comparison");
    expect(
      within(compare).queryByRole("button", { name: "Publish again" }),
    ).not.toBeInTheDocument();
    fireEvent.click(within(compare).getByRole("button", { name: "Close" }));
    expect(discardPreview).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

    openRepublish();
    expect(requestPreview).toHaveBeenLastCalledWith("retained_same_path");
    rerender(<Harness sourceGroupName="other-position" />);
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

    openRepublish();
    rerender(
      <Harness
        sourceGroupName="other-position"
        admissionRevision="operation"
      />,
    );
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    openRepublish();
    expect(screen.getByRole("dialog", { name: "Republish" })).toBeVisible();
  });
});
