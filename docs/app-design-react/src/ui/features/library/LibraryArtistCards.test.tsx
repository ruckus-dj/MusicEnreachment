import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it } from "vitest";
import {
  type LibraryArtistCard,
  LibraryArtistCards,
} from "./LibraryArtistCards";
import type { LibraryArtistPhoto } from "./LibraryArtistPhoto";

const photoURL = "https://upload.wikimedia.org/artist-1-thumb.jpg";

const photo: LibraryArtistPhoto = {
  src: photoURL,
};

function artist(overrides: Partial<LibraryArtistCard> = {}): LibraryArtistCard {
  return {
    id: "artist-1",
    name: "Album Artist",
    href: "#/library/artists/artist-1",
    monogram: "A",
    palette: "clay",
    genres: [],
    releaseCount: 1,
    positionCount: 2,
    availableCount: 1,
    publishedCount: 1,
    selection: {
      isSelected: false,
      isIndeterminate: false,
      isDisabled: false,
      onChange: () => {},
    },
    ...overrides,
  };
}

it("renders a photo and caption in the existing art slot", () => {
  const { container } = render(
    <LibraryArtistCards locale="en" artists={[artist({ photo })]} />,
  );
  const image = container.querySelector("img");

  expect(image).toHaveAttribute("src", photoURL);
  expect(image).toHaveAttribute("alt", "");
  expect(image).toHaveAttribute("loading", "lazy");
  expect(image).toHaveAttribute("referrerpolicy", "no-referrer");
  expect(screen.getByText(/Cropped thumbnail/)).toBeVisible();
});

it("keeps the monogram and hides the caption when no photo is supplied or the photo fails", () => {
  const { container, rerender } = render(
    <LibraryArtistCards locale="en" artists={[artist()]} />,
  );
  const artSlot = () => container.querySelector('[data-palette="clay"]');
  expect(container.querySelector("img")).toBeNull();
  expect(artSlot()).toHaveTextContent("A");
  expect(screen.queryByText(/Cropped thumbnail/)).not.toBeInTheDocument();

  rerender(<LibraryArtistCards locale="en" artists={[artist({ photo })]} />);
  const image = container.querySelector("img");
  expect(image).not.toBeNull();
  expect(artSlot()).not.toHaveTextContent("A");
  if (!image) throw new Error("missing artist photo");
  fireEvent.error(image);

  expect(container.querySelector("img")).toBeNull();
  expect(artSlot()).toHaveTextContent("A");
  expect(screen.queryByText(/Cropped thumbnail/)).not.toBeInTheDocument();
});
