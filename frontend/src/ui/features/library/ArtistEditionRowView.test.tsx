import { render } from "@testing-library/react";
import { expect, it } from "vitest";
import { ArtistEditionRowView } from "./ArtistEditionRowView";
import type { ArtistEditionModel } from "./ArtistScreenView";

const edition: ArtistEditionModel = {
  key: "release-first-light",
  title: "First Light",
  year: "2020",
  catalog: "CAT-1",
  ariaLabel: "First Light · 2020 · CAT-1",
  artwork: {
    title: "First Light",
    palette: "forest",
    imageSrc: "https://example.com/cover.jpg",
  },
  positionCount: 0,
  country: "US",
  label: "Label",
  publishedCount: 0,
  providerTrackCount: 0,
  metadataChangedCount: 0,
};

it("uses the enlarged uncropped summary artwork", () => {
  const { container } = render(
    <ArtistEditionRowView locale="en" edition={edition} />,
  );
  const artwork = container.querySelector('[data-artwork-size="summary"]');

  expect(artwork).toHaveClass("size-24");
  expect(artwork).toHaveClass("min-[1200px]:size-26");
  expect(container.querySelector("img")).toHaveClass("object-contain");
});
