import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import {
  ArtistMissingGroupChooserOutlet,
  type ArtistMissingGroupChooserSource,
} from "./ArtistMissingGroupChooserView";

function sourceFor(total: number, key = "absent-group") {
  const useEditionPage = vi.fn<
    ArtistMissingGroupChooserSource["useEditionPage"]
  >(({ offset, limit }) => ({
    status: "ready",
    total,
    editions: Array.from(
      { length: Math.min(total - offset, limit) },
      (_, index) => {
        const number = offset + index + 1;
        return {
          key: `edition-${number}`,
          label: `Edition ${number}`,
          trackCount: null,
        };
      },
    ),
  }));
  const useEditionTracks = vi.fn<
    ArtistMissingGroupChooserSource["useEditionTracks"]
  >(({ editionKey }) => ({
    status: "ready",
    tracks: editionKey
      ? {
          tracks: [{ title: `Track from ${editionKey}`, key: editionKey }],
          trackCount: 1,
        }
      : null,
  }));
  return { key, useEditionPage, useEditionTracks };
}

it("opens and hides the sole edition's tracks without an edition choice", () => {
  const source = sourceFor(1);
  render(
    <ArtistMissingGroupChooserOutlet
      groupTitle="Album"
      locale="en"
      source={source}
    />,
  );

  expect(source.useEditionPage).toHaveBeenLastCalledWith({
    groupKey: source.key,
    enabled: false,
    offset: 0,
    limit: 50,
  });
  expect(source.useEditionTracks).toHaveBeenLastCalledWith({
    groupKey: source.key,
    editionKey: null,
  });
  fireEvent.click(screen.getByRole("button", { name: "Show tracks" }));
  expect(screen.queryByRole("combobox")).not.toBeInTheDocument();
  expect(screen.getByText("Track from edition-1")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Hide tracks" }));
  expect(screen.queryByText("Track from edition-1")).not.toBeInTheDocument();
  expect(source.useEditionTracks).toHaveBeenLastCalledWith({
    groupKey: source.key,
    editionKey: null,
  });
});

it("reads tracks only for an explicit choice and keeps it across pages and picker closes", () => {
  const source = sourceFor(51);
  const renderChooser = (source: ArtistMissingGroupChooserSource) => (
    <ArtistMissingGroupChooserOutlet
      groupTitle="Album"
      locale="en"
      source={source}
    />
  );
  const view = render(renderChooser(source));
  fireEvent.click(screen.getByRole("button", { name: "Browse editions" }));
  expect(source.useEditionTracks).toHaveBeenLastCalledWith({
    groupKey: source.key,
    editionKey: null,
  });
  const picker = screen.getByRole("combobox");
  fireEvent.change(picker, { target: { value: "edition-1" } });
  expect(screen.getByText("Track from edition-1")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "More editions" }));
  expect(source.useEditionPage).toHaveBeenLastCalledWith({
    groupKey: source.key,
    enabled: true,
    offset: 50,
    limit: 50,
  });
  expect(picker).toHaveValue("edition-1");
  expect(screen.getByRole("option", { name: "Edition 51" })).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Choose an edition" }));
  expect(screen.queryByRole("combobox")).not.toBeInTheDocument();
  expect(screen.getByText("Track from edition-1")).toBeVisible();
  expect(source.useEditionTracks).toHaveBeenLastCalledWith({
    groupKey: source.key,
    editionKey: "edition-1",
  });

  view.rerender(renderChooser(sourceFor(51, "another-group")));
  expect(screen.queryByText("Track from edition-1")).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Browse editions" }));
  expect(screen.getByRole("combobox")).toHaveValue("");
  expect(screen.queryByRole("option", { name: "Edition 51" })).toBeNull();
});
