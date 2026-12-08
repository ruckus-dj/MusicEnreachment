import "@testing-library/jest-dom/vitest";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { LibraryArtistReleaseTrackRow } from "./LibraryArtistReleaseTracksView";
import type { ReleaseCoverEditorModel } from "./ReleaseCoverEditorOutlet";
import {
  ReleaseOverviewView,
  type ReleaseOverviewViewProps,
} from "./ReleaseOverviewView";

const track: LibraryArtistReleaseTrackRow = {
  id: "room-1",
  positionNumber: { kind: "sequence", position: 1 },
  title: "First Room",
  href: "#/library/releases/rooms/positions/room-1",
  durationMs: 155_000,
  sourceCount: 1,
  availableSourceCount: 1,
  publication: { state: "not-published" },
};

type ContentProps = Extract<
  ReleaseOverviewViewProps,
  { heading: { title: string } }
>;

function cover(
  overrides: Partial<ReleaseCoverEditorModel> = {},
): ReleaseCoverEditorModel {
  return {
    releaseId: "rooms",
    selected: { imageSrc: "/rooms.webp" },
    busy: false,
    applyDisabled: true,
    retryDisabled: false,
    stageUpload: vi.fn(),
    onApply: vi.fn(),
    onRetry: vi.fn(),
    candidates: {
      status: "loaded",
      items: [
        {
          id: "front",
          front: true,
          back: false,
          types: ["Front"],
          comment: "",
          thumbnailSrc: "/rooms.webp",
        },
      ],
      onReveal: vi.fn(),
      onRetry: vi.fn(),
      onSelect: vi.fn(),
    },
    ...overrides,
  };
}

function content(
  overrides: Partial<ContentProps> = {},
): ReleaseOverviewViewProps {
  return {
    locale: "en",
    libraryHref: "#/library",
    heading: {
      title: "Collected Rooms",
      year: "2024",
      country: "GB",
      label: "Field Records",
      catalog: "FR-024",
      artwork: { imageSrc: "/rooms.webp", imageAlt: "Collected Rooms cover" },
      counts: { positions: 1, published: 0 },
      durationSeconds: 155,
    },
    credentials: [
      {
        name: "Mira Vale",
        href: "#/library/artists/mira",
        joinPhrase: "",
      },
    ],
    media: [
      {
        key: "rooms:medium:1",
        number: 1,
        title: "Disc",
        format: "CD",
        tracks: [track],
      },
    ],
    ...overrides,
  };
}

describe("ReleaseOverviewView", () => {
  it("keeps publication out of the overview until tracks are selected", () => {
    const onPrepare = vi.fn();
    const publication: NonNullable<ContentProps["publication"]> = {
      key: "rooms",
      useModel: () => ({
        positions: [
          {
            id: track.id,
            label: track.title,
            status: { kind: "not-prepared" },
          },
        ],
        inspectPosition: () => ({ kind: "not-prepared" }),
        canPrepare: true,
        onPrepare,
      }),
    };
    const props = content({ publication });
    const { rerender } = render(<ReleaseOverviewView {...props} />);
    expect(
      screen.queryByRole("button", { name: /publication preview/i }),
    ).toBeNull();
    expect(screen.queryByRole("dialog")).toBeNull();

    rerender(
      <ReleaseOverviewView
        {...content({
          publication,
          media: [
            {
              key: "rooms:medium:1",
              number: 1,
              title: "Disc",
              format: "CD",
              tracks: [
                {
                  ...track,
                  selection: { isSelected: true, onChange: vi.fn() },
                },
              ],
            },
          ],
        })}
      />,
    );
    fireEvent.click(
      screen.getByRole("button", { name: /publication preview/i }),
    );
    fireEvent.click(
      within(
        screen.getByRole("dialog", { name: "Publication preview" }),
      ).getByRole("button", { name: "Prepare preview" }),
    );
    expect(onPrepare).toHaveBeenCalledOnce();
  });

  it("keeps tracks immediately available and reveals metadata details on demand", () => {
    render(
      <ReleaseOverviewView
        {...content({
          providerRefresh: { issue: "Provider refresh" },
        })}
      />,
    );

    expect(
      screen.getByRole("heading", { name: "Media and positions" }),
    ).toBeVisible();
    expect(screen.getByRole("link", { name: /First Room/ })).toBeVisible();
    expect(screen.getByRole("columnheader", { name: "Sources" })).toBeVisible();
    expect(
      screen.queryByRole("columnheader", { name: "Has audio" }),
    ).toBeNull();
    expect(
      screen.queryByRole("columnheader", { name: "Source links" }),
    ).toBeNull();
    const sourceValues = screen.getAllByTitle("Available / linked sources");
    expect(sourceValues[0]).toHaveTextContent("1/1");
    expect(sourceValues[0]).toHaveTextContent("Available / linked sources:");
    expect(screen.getByText("Provider refresh")).not.toBeVisible();

    const details = screen.getByRole("button", { name: "Details" });
    expect(details).toHaveAttribute("aria-expanded", "false");
    fireEvent.click(details);

    expect(details).toHaveAttribute("aria-expanded", "true");
    expect(screen.getByText("Provider refresh")).toBeVisible();
  });

  it("keeps a known source total when availability is unknown", () => {
    render(
      <ReleaseOverviewView
        {...content({
          media: [
            {
              key: "rooms:medium:1",
              number: 1,
              title: "Disc",
              format: "CD",
              tracks: [
                {
                  ...track,
                  sourceCount: 2,
                  availableSourceCount: undefined,
                },
              ],
            },
          ],
        })}
      />,
    );

    expect(
      screen.getAllByTitle("Available / linked sources")[0],
    ).toHaveTextContent("—/2");
  });

  it("renders artist credits and a validated provider link in the compact header", () => {
    render(
      <ReleaseOverviewView
        {...content({
          heading: {
            ...(content() as ContentProps).heading,
            providerHref: "https://musicbrainz.org/release/abc",
            providerText: "MusicBrainz · abc",
          },
        })}
      />,
    );

    expect(screen.getByRole("link", { name: "Mira Vale" })).toHaveAttribute(
      "href",
      "#/library/artists/mira",
    );
    expect(screen.getByRole("link", { name: /MusicBrainz/ })).toHaveAttribute(
      "href",
      "https://musicbrainz.org/release/abc",
    );
    expect(screen.queryByText("MusicBrainz · abc")).toBeNull();
  });

  it("opens the accessible cover dialog from the cover and closes it without applying", () => {
    const model = cover({ applyDisabled: false });
    render(<ReleaseOverviewView {...content({ cover: model })} />);

    const trigger = screen.getByRole("button", {
      name: "Change release cover: Collected Rooms",
    });
    expect(trigger).toHaveAttribute("aria-haspopup", "dialog");
    fireEvent.click(trigger);

    expect(
      screen.getByRole("dialog", { name: "Release cover: Collected Rooms" }),
    ).toBeVisible();
    expect(
      screen.getByRole("heading", { name: "Available covers" }),
    ).toBeVisible();
    expect(screen.getByLabelText("Choose PNG or JPEG")).toBeVisible();

    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(model.onApply).not.toHaveBeenCalled();
  });

  it("applies only from the explicit dialog action", () => {
    const model = cover({
      pending: { imageSrc: "/rooms.webp" },
      applyDisabled: false,
    });
    render(<ReleaseOverviewView {...content({ cover: model })} />);

    fireEvent.click(
      screen.getByRole("button", {
        name: "Change release cover: Collected Rooms",
      }),
    );
    fireEvent.click(screen.getByRole("button", { name: "Apply" }));
    expect(model.onApply).toHaveBeenCalledTimes(1);
  });

  it("keeps the primary artist publication blocker visible outside details", () => {
    render(
      <ReleaseOverviewView
        {...content({
          primaryArtist: {
            options: [{ id: "mira", name: "Mira Vale" }],
            selectedId: null,
            onChange: vi.fn(),
          },
          primaryArtistResolution: {
            ready: false,
            backHref: "#/incoming/publication",
            trackHref: "#/library/releases/rooms/positions/room-1",
          },
        })}
      />,
    );

    expect(
      screen.getByText(
        "Choose the primary artist for the publication path. The release credits will not change.",
      ),
    ).toBeVisible();
    expect(
      screen.getByRole("combobox", { name: "Release primary artist" }),
    ).toBeVisible();
    expect(
      screen.getByRole("link", { name: "Back to publication queue" }),
    ).toBeVisible();
  });
});
