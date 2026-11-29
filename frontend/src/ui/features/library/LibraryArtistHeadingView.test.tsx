import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it } from "vitest";
import { LibraryArtistHeadingView } from "./LibraryArtistHeadingView";
import type { LibraryArtistPhoto } from "./LibraryArtistPhoto";

const photo: LibraryArtistPhoto = {
  src: "https://upload.wikimedia.org/mira.jpg",
  caption: "Mira portrait",
  author: "Jane Doe",
  license: "CC0",
  licenseUrl: "https://creativecommons.org/publicdomain/zero/1.0/",
  sourceUrl: "https://commons.wikimedia.org/wiki/File:Mira.jpg",
};

const heading = {
  locale: "en" as const,
  name: "Mira",
  genres: ["Jazz"],
  count: { releases: 2, positions: 10, published: 8 },
};

it("renders the portrait as a decorative no-referrer image with its credit", () => {
  const { container } = render(
    <LibraryArtistHeadingView {...heading} photo={photo} />,
  );
  const image = container.querySelector("img");

  expect(image).toHaveAttribute("src", photo.src);
  expect(image).toHaveAttribute("alt", "");
  expect(image).toHaveAttribute("aria-hidden", "true");
  expect(image).toHaveAttribute("referrerpolicy", "no-referrer");
  expect(screen.getByText(/Mira portrait/)).toBeVisible();
  expect(screen.getByText(/Jane Doe/)).toBeVisible();
  expect(screen.getByRole("link", { name: "CC0" })).toHaveAttribute(
    "href",
    photo.licenseUrl,
  );
  expect(
    screen.getByRole("link", { name: "Wikimedia Commons" }),
  ).toHaveAttribute("href", photo.sourceUrl);
});

it("keeps the compact monogram and drops the credit without a photo", () => {
  const { container } = render(<LibraryArtistHeadingView {...heading} />);

  expect(container.querySelector("img")).toBeNull();
  expect(screen.getByText("M")).toBeVisible();
  expect(screen.queryByText(/Photo/)).not.toBeInTheDocument();
});

it("falls back to the compact monogram when the portrait fails", () => {
  const { container } = render(
    <LibraryArtistHeadingView {...heading} photo={photo} />,
  );
  const image = container.querySelector("img");
  if (!image) throw new Error("missing artist portrait");

  fireEvent.error(image);

  expect(container.querySelector("img")).toBeNull();
  expect(screen.getByText("M")).toBeVisible();
  expect(screen.queryByText(/Mira portrait/)).not.toBeInTheDocument();
});

it("keeps the artist selection control attached to the portrait area", () => {
  render(
    <LibraryArtistHeadingView
      {...heading}
      photo={photo}
      selection={{ total: 10, selected: 0, onChange: () => {} }}
    />,
  );

  expect(
    screen.getByRole("checkbox", {
      name: "Select all positions by Mira",
    }),
  ).toBeVisible();
});
