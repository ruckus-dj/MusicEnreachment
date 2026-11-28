import { render, screen } from "@testing-library/react";
import { expect, it } from "vitest";
import { MusicBrainzSourceLink } from "./MusicBrainzSourceLink";

it("renders one external provider page anchor", () => {
  render(
    <MusicBrainzSourceLink
      href="https://mb.example.test/artist/123"
      locale="en"
    />,
  );

  const link = screen.getByRole("link", { name: "MusicBrainz" });
  expect(link).toHaveAttribute("href", "https://mb.example.test/artist/123");
  expect(link).toHaveAttribute("target", "_blank");
  expect(link).toHaveAttribute("rel", "noreferrer");
});

it("hides the source link when no object page is available", () => {
  const { container } = render(
    <MusicBrainzSourceLink href={null} locale="ru" />,
  );

  expect(container).toBeEmptyDOMElement();
  expect(
    screen.queryByRole("link", { name: "MusicBrainz" }),
  ).not.toBeInTheDocument();
});
