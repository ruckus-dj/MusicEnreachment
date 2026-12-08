import { act, fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { createI18n } from "../../i18n/I18nProvider";
import type {
  IncomingListFile,
  IncomingListGroup,
  IncomingListModel,
  IncomingRegrouped,
} from "./IncomingListModel";
import { IncomingListOutlet } from "./IncomingListOutlet";

const { I18nProvider } = createI18n({
  catalog: {},
  defaultLocale: "en",
  defaultPreference: "en",
  languageStorageKey: "incoming-list-test-language",
});

const file: IncomingListFile = {
  id: "file",
  name: "01.flac",
  title: "Test audio",
  canMove: true,
  canCreateGroup: false,
};

function row(
  id: string,
  name: string,
  files: IncomingListFile[],
): IncomingListGroup {
  return {
    id,
    name,
    files,
    members: files.length,
    ready: files.length,
    paths: files.length,
    folderPaths: [],
  };
}

function model(
  groups: NonNullable<IncomingListModel["groups"]>,
): IncomingListModel {
  return {
    locale: "en",
    refresh: vi.fn(),
    matchingCount: groups.rows.length,
    groups,
  };
}

async function openFileMenu() {
  fireEvent.click(
    screen.getByRole("button", { name: "File actions: Test audio" }),
  );
  return screen.findByRole("menuitem", { name: "Move to…" });
}

it("tears down a portaled file menu while hidden and restores the URL disclosure on return", async () => {
  window.history.replaceState(null, "", "#/incoming-groups?group=source");
  const list = model({
    rows: [row("source", "Source", [file]), row("target", "Target", [])],
    move: vi.fn(),
    split: vi.fn(),
  });
  const { rerender } = render(<IncomingListOutlet model={list} />, {
    wrapper: I18nProvider,
  });
  const move = await openFileMenu();
  rerender(<IncomingListOutlet model={{ ...list, hidden: true }} />);
  expect(move).not.toBeInTheDocument();

  rerender(<IncomingListOutlet model={list} />);
  expect(
    screen.getByRole("button", { name: "Files in Source" }),
  ).toHaveAttribute("aria-expanded", "true");
  expect(
    screen.getByRole("button", { name: "File actions: Test audio" }),
  ).toBeVisible();
  expect(screen.queryByRole("menu")).not.toBeInTheDocument();
});

it("reconciles URL disclosures and waits for the accepted destination before restoring focus", async () => {
  window.history.replaceState(null, "", "#/incoming-groups?group=source");
  let accept: (result: IncomingRegrouped) => void = () => undefined;
  const action = new Promise<IncomingRegrouped>((resolve) => {
    accept = resolve;
  });
  const move = vi.fn(() => action);
  const split = vi.fn();
  const { rerender } = render(
    <IncomingListOutlet
      model={model({
        rows: [row("source", "Source", [file]), row("target", "Target", [])],
        move,
        split,
      })}
    />,
    { wrapper: I18nProvider },
  );
  const menuItem = await openFileMenu();
  menuItem.focus();
  fireEvent.keyDown(menuItem, { key: "ArrowRight" });
  fireEvent.click(await screen.findByRole("menuitem", { name: "Target" }));
  expect(move).toHaveBeenCalledWith("source", "file", "target");

  await act(async () =>
    accept({
      destinationGroupId: "new-target",
      remappedGroupIds: new Map([
        ["source", undefined],
        ["target", "new-target"],
      ]),
    }),
  );
  expect(window.location.hash).toBe("#/incoming-groups");
  expect(
    screen.getByRole("button", { name: "Files in Target" }),
  ).not.toHaveFocus();

  rerender(
    <IncomingListOutlet
      model={model({
        rows: [row("new-target", "Target", [file])],
        move,
        split,
      })}
    />,
  );
  expect(screen.getByRole("button", { name: "Files in Target" })).toHaveFocus();
});
