import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import {
  type LibraryAlbumPosition,
  LibraryAlbumPositionsView,
} from "./LibraryAlbumPositionsView";

const selection = {
  isSelected: false,
  isIndeterminate: false,
  isDisabled: false,
  onChange: () => undefined,
};

function position(
  overrides: Partial<LibraryAlbumPosition> = {},
): LibraryAlbumPosition {
  return {
    id: "position-1",
    positionNumber: { kind: "sequence", position: 1 },
    title: "First Light",
    recordingHref: "#/library/positions/position-1",
    tagsHref: "#/library/positions/position-1",
    sourceCount: 2,
    availableSourceCount: 1,
    sourceLabel: "FLAC",
    selection,
    ...overrides,
  };
}

function renderPositions(
  locale: "en" | "ru",
  layout: "desktop" | "mobile",
  positions: readonly LibraryAlbumPosition[] = [position()],
) {
  return render(
    <LibraryAlbumPositionsView
      locale={locale}
      releaseTitle="North"
      layout={layout}
      positions={positions}
    />,
  );
}

const layouts = ["desktop", "mobile"] as const;

describe("LibraryAlbumPositionsView", () => {
  for (const layout of layouts) {
    it(`formats numbering and selected source measurements in the ${layout} layout`, () => {
      renderPositions("en", layout, [
        position({
          positionNumber: { kind: "medium-index", medium: 2, position: 0 },
          audio: { sampleRateHz: 44100, bitRate: 0 },
        }),
      ]);

      expect(screen.getByText("2.0")).toBeVisible();
      expect(screen.getByText("44.1 kHz · 0 bit/s")).toHaveClass(
        "rounded-full",
      );
    });

    it(`shows available sources out of the total in the ${layout} layout`, () => {
      renderPositions("en", layout);

      const availability = screen.getByTitle("Available / linked sources");
      expect(availability).toHaveTextContent("Available / linked sources:");
      expect(availability).toHaveTextContent("1/2");
      expect(screen.getByText("FLAC")).toBeVisible();
    });
  }

  it("keeps a known total when availability is unknown", () => {
    renderPositions("en", "desktop", [
      position({ availableSourceCount: undefined }),
    ]);

    expect(screen.getByTitle("Available / linked sources")).toHaveTextContent(
      "—/2",
    );
  });

  it("keeps known zero values", () => {
    renderPositions("en", "desktop", [
      position({ sourceCount: 0, availableSourceCount: 0 }),
    ]);

    expect(screen.getByTitle("Available / linked sources")).toHaveTextContent(
      "0/0",
    );
  });

  it("localizes the availability hint", () => {
    renderPositions("ru", "mobile");

    expect(screen.getByTitle("Доступно / всего связано")).toHaveTextContent(
      "1/2",
    );
  });
});
