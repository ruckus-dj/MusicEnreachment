import { fireEvent, render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import {
  type ArtistHeadingModel,
  ArtistScreenView,
  type ArtistScreenViewContent,
} from "./ArtistScreenView";

const heading: ArtistHeadingModel = {
  name: "Mira",
  genres: ["Jazz"],
  count: {
    releases: 2,
    positions: 10,
    published: 4,
    missing: 0,
    local: 2,
  },
};

const content: ArtistScreenViewContent = {
  deletion: { kind: "button", isDisabled: false },
  metadataCard: (
    <section aria-label="Artist metadata">
      <p>Editable metadata</p>
    </section>
  ),
  query: "",
  filter: "all",
  onQueryChange: () => undefined,
  onFilterChange: () => undefined,
  editionsKey: "mira",
  releases: { state: "ready", rows: [] },
};

function artistView(
  overrides: Partial<ArtistHeadingModel & ArtistScreenViewContent> = {},
) {
  const { tagFocus, ...rest } = overrides;
  return (
    <ArtistScreenView
      locale="en"
      libraryHref="#/library"
      heading={{ ...heading, ...rest }}
      deletion={rest.deletion ?? content.deletion}
      metadataCard={rest.metadataCard ?? content.metadataCard}
      query={rest.query ?? content.query}
      filter={rest.filter ?? content.filter}
      onQueryChange={rest.onQueryChange ?? content.onQueryChange}
      onFilterChange={rest.onFilterChange ?? content.onFilterChange}
      editionsKey={rest.editionsKey ?? content.editionsKey}
      releases={rest.releases ?? content.releases}
      tagFocus={tagFocus}
    />
  );
}

function renderArtist(overrides?: Parameters<typeof artistView>[0]) {
  return render(artistView(overrides));
}

it("keeps metadata and deletion collapsed in one artist details disclosure", () => {
  renderArtist();

  const details = screen.getByRole("button", { name: "Details" });
  expect(details).toHaveAttribute("aria-expanded", "false");
  expect(screen.queryByText("Editable metadata")).not.toBeVisible();

  fireEvent.click(details);

  expect(details).toHaveAttribute("aria-expanded", "true");
  const panel = screen.getByRole("group", { name: "Details" });
  expect(within(panel).getByText("Editable metadata")).toBeVisible();
  expect(
    within(panel).getByRole("button", { name: "Delete artist" }),
  ).toBeVisible();
});

it("shows the details before focusing an artist tag deep link", () => {
  const ref = vi.fn<(node: HTMLDivElement | null) => void>();

  renderArtist({ tagFocus: { scope: "artist", ref } });

  expect(screen.getByRole("button", { name: "Details" })).toHaveAttribute(
    "aria-expanded",
    "true",
  );
  expect(screen.getByText("Editable metadata")).toBeVisible();
  const focused = ref.mock.calls.at(-1)?.[0];
  expect(focused).toHaveProperty("tabIndex", -1);
  expect(focused).toContainElement(screen.getByText("Editable metadata"));
});

it("reveals and focuses details for a new request after manually collapsing", () => {
  const view = renderArtist();
  const first = vi.fn((node: HTMLDivElement | null) => node?.focus());
  const second = vi.fn((node: HTMLDivElement | null) => node?.focus());
  view.rerender(artistView({ tagFocus: { scope: "artist", ref: first } }));
  expect(first.mock.calls.at(-1)?.[0]).toHaveFocus();

  fireEvent.click(screen.getByRole("button", { name: "Details" }));
  expect(screen.getByRole("button", { name: "Details" })).toHaveAttribute(
    "aria-expanded",
    "false",
  );
  view.rerender(artistView({ tagFocus: { scope: "artist", ref: second } }));
  expect(second.mock.calls.at(-1)?.[0]).toHaveFocus();
});

it("preserves details for filtering but resets them for a different artist", () => {
  const view = renderArtist();
  const button = () => screen.getByRole("button", { name: "Details" });
  fireEvent.click(button());
  view.rerender(artistView({ query: "North" }));
  expect(button()).toHaveAttribute("aria-expanded", "true");
  view.rerender(artistView({ name: "Arden", editionsKey: "arden" }));
  expect(button()).toHaveAttribute("aria-expanded", "false");
});

it("keeps the release list controls forward of the collapsed details", () => {
  renderArtist();

  const details = screen.getByRole("button", { name: "Details" });
  const releases = screen.getByRole("heading", { name: "Releases", level: 2 });
  const search = screen.getByRole("searchbox");

  expect(releases).toBeVisible();
  expect(search).toBeVisible();
  expect(
    details.compareDocumentPosition(releases) &
      Node.DOCUMENT_POSITION_FOLLOWING,
  ).toBeTruthy();
});

it("renders the exact provider page as the header source link", () => {
  const providerHref = "https://musicbrainz.org/artist/8f6bd1e4-fbe1-4f50";
  renderArtist({ providerHref });

  expect(
    screen.getAllByRole("link").map((link) => link.getAttribute("href")),
  ).toContain(providerHref);
});
