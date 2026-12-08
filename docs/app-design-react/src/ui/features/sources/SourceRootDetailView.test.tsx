import { act, fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import { SourcesContent, type SourcesPage } from "./SourcesRouteOutlet";
import type {
  SourceRootRemovalModel,
  SourceRootRemoveResult,
} from "./sourceRootCommands";

const snapshot = {
  id: "archive",
  path: "/archive",
  locationCount: 2,
};

function detail(removal: SourceRootRemovalModel): SourcesPage {
  return {
    view: "detail",
    detail: "root",
    locale: "en",
    headingId: "source-title",
    heading: { title: "Archive", sourcesHref: "#/sources" },
    overview: {
      name: "Archive",
      path: removal.snapshot.path,
      mode: "in_place",
      availability: "available",
      inventory: { count: removal.snapshot.locationCount },
    },
    removal,
  };
}

function RootPage({ page }: { page: SourcesPage }) {
  return (
    <SourcesContent
      route={{ view: "detail", id: snapshot.id }}
      useReaders={() => ({
        useList: () => {
          throw new Error("Unexpected list route");
        },
        useRoot: () => page,
        useLocation: () => {
          throw new Error("Unexpected location route");
        },
      })}
    />
  );
}

beforeEach(() => {
  window.location.hash = "#/sources/archive";
});

it("keeps the opened snapshot, renders a rejected result, and keeps the current route", async () => {
  const remove = vi.fn<SourceRootRemovalModel["remove"]>().mockResolvedValue({
    ok: false,
    reason: "rejected",
    error: { type: "message", key: "deleteConfirmationStale" },
  });
  const view = render(<RootPage page={detail({ snapshot, remove })} />);
  fireEvent.click(
    screen.getByRole("button", { name: "Remove source Archive" }),
  );
  view.rerender(
    <RootPage
      page={detail({
        snapshot: { ...snapshot, path: "/new-archive", locationCount: 4 },
        remove,
      })}
    />,
  );
  expect(screen.getByRole("dialog")).toHaveTextContent(
    "File records in inventory: 2.",
  );
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Confirm removal" }));
  });
  expect(remove).toHaveBeenCalledExactlyOnceWith(snapshot);
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Deletion confirmation no longer matches the current source",
  );
  expect(screen.getByRole("alert")).toHaveFocus();
  expect(window.location.hash).toBe("#/sources/archive");
});

it("does not navigate on a delayed acceptance after leaving the source", async () => {
  let settle!: (result: SourceRootRemoveResult) => void;
  const remove = vi.fn(
    () =>
      new Promise<SourceRootRemoveResult>((resolve) => {
        settle = resolve;
      }),
  );
  render(<RootPage page={detail({ snapshot, remove })} />);
  fireEvent.click(
    screen.getByRole("button", { name: "Remove source Archive" }),
  );
  const confirm = screen.getByRole("button", { name: "Confirm removal" });
  fireEvent.click(confirm);
  expect(confirm).toBeDisabled();
  fireEvent.click(confirm);
  expect(remove).toHaveBeenCalledOnce();

  window.location.hash = "#/operations";
  await act(async () => settle({ ok: true }));
  expect(window.location.hash).toBe("#/operations");
});
