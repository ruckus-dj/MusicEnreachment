import { fireEvent, render, screen } from "@testing-library/react";
import { useEffect } from "react";
import { afterEach, expect, it, vi } from "vitest";
import {
  LibraryReleaseWorkspaceView,
  type LibraryReleaseWorkspaceViewProps,
} from "./LibraryReleaseWorkspaceView";

const releaseId = "edition";
const releaseHref = "#/library/releases/edition";
const positionHref = `${releaseHref}/positions/position`;
const model: LibraryReleaseWorkspaceViewProps = {
  locale: "en",
  overview: {
    libraryHref: "#/library",
    heading: {
      title: "Test edition",
      artwork: {},
      counts: { positions: 1, published: 0 },
    },
    media: [],
    credentials: [],
    providerRefresh: { issue: "Provider detail" },
  },
  positions: [{ id: "position", screen: {} }],
};

function setHash(hash: string) {
  window.history.replaceState(null, "", `${window.location.pathname}${hash}`);
}

afterEach(() => setHash(""));

it("owns position tab navigation and preserves the queue return context", () => {
  const address = {
    releaseId,
    positionId: "position",
    tab: "metadata",
    from: "publication-queue",
  } as const;
  setHash(`${positionHref}?tab=metadata&from=publication-queue`);
  const { rerender } = render(
    <LibraryReleaseWorkspaceView
      {...model}
      address={address}
      replacePositionTab
    />,
  );
  const historyLength = window.history.length;
  expect(
    screen.getByRole("tab", { name: "Metadata", selected: true }),
  ).toBeVisible();
  fireEvent.click(screen.getByRole("tab", { name: "Files and publication" }));
  expect(window.location.hash).toBe(
    `${positionHref}?tab=publication&from=publication-queue`,
  );
  expect(window.history.length).toBe(historyLength);

  rerender(
    <LibraryReleaseWorkspaceView
      {...model}
      address={{ ...address, tab: "overview" }}
      replacePositionTab
    />,
  );
  expect(
    screen.getByRole("tab", { name: "Overview", selected: true }),
  ).toBeVisible();
});

it("retains edition details on same-release navigation and resets them on another edition", () => {
  const { rerender } = render(
    <LibraryReleaseWorkspaceView {...model} address={{ releaseId }} />,
  );
  fireEvent.click(screen.getByRole("button", { name: "Details" }));
  expect(screen.getByText("Provider detail")).toBeVisible();
  rerender(
    <LibraryReleaseWorkspaceView
      {...model}
      address={{ releaseId, positionId: "position" }}
    />,
  );
  expect(screen.queryByRole("heading", { name: "Test edition" })).toBeNull();
  rerender(<LibraryReleaseWorkspaceView {...model} address={{ releaseId }} />);
  expect(screen.getByText("Provider detail")).toBeVisible();
  rerender(
    <LibraryReleaseWorkspaceView
      {...model}
      address={{ releaseId: "another" }}
    />,
  );
  expect(screen.getByText("Provider detail")).not.toBeVisible();
});

it("shows a missing position in the available edition frame", () => {
  render(
    <LibraryReleaseWorkspaceView
      {...model}
      address={{ releaseId, positionId: "missing" }}
    />,
  );
  expect(screen.getByRole("heading", { name: "Test edition" })).toBeVisible();
  expect(screen.getByRole("alert")).toBeVisible();
  expect(screen.getByRole("link", { name: "← Full release" })).toHaveAttribute(
    "href",
    releaseHref,
  );
  expect(screen.queryByRole("tablist")).toBeNull();
});

it("keeps a visited position's preview mounted when switching views", () => {
  const mount = vi.fn();
  const unmount = vi.fn();
  const positions = [
    {
      id: "position",
      screen: {
        contextualPublication: {
          key: "position-preview",
          useModel() {
            useEffect(() => {
              mount();
              return unmount;
            }, [mount, unmount]);
            return { locale: "en" as const, sourceGroupName: "Preview source" };
          },
        },
      },
    },
    { id: "another-position", screen: {} },
  ];
  const { rerender } = render(
    <LibraryReleaseWorkspaceView
      {...model}
      positions={positions}
      address={{ releaseId }}
    />,
  );
  expect(mount).not.toHaveBeenCalled();
  rerender(
    <LibraryReleaseWorkspaceView
      {...model}
      positions={positions}
      address={{ releaseId, positionId: "position" }}
    />,
  );
  expect(mount).toHaveBeenCalledTimes(1);
  rerender(
    <LibraryReleaseWorkspaceView
      {...model}
      positions={positions}
      address={{ releaseId, positionId: "another-position" }}
    />,
  );
  expect(unmount).not.toHaveBeenCalled();
  rerender(
    <LibraryReleaseWorkspaceView
      {...model}
      positions={positions}
      address={{ releaseId: "another-edition" }}
    />,
  );
  expect(unmount).toHaveBeenCalledTimes(1);
});

it("only follows a deletion result while the exact release is still open", () => {
  setHash("#/library/releases/unrelated");
  const { rerender } = render(
    <LibraryReleaseWorkspaceView
      {...model}
      address={{ releaseId }}
      outcome="release-deleted"
    />,
  );
  expect(window.location.hash).toBe("#/library/releases/unrelated");
  rerender(<LibraryReleaseWorkspaceView {...model} address={{ releaseId }} />);
  setHash(positionHref);
  rerender(
    <LibraryReleaseWorkspaceView
      {...model}
      address={{ releaseId, positionId: "position" }}
      outcome="release-deleted"
    />,
  );
  expect(window.location.hash).toBe("#/library");
});
