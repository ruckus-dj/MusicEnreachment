import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import {
  type IncomingCreationResult,
  IncomingCreationRouteOutlet,
  type IncomingCreationSelection,
} from "./IncomingCreationOutlet";
import {
  type IncomingMatchingRoute,
  incomingGroupMatchingHref,
} from "./incomingGroupsRoute";

const route: IncomingMatchingRoute = {
  view: "matching",
  groupId: "group one",
  releaseId: "previous",
  localReleaseId: "prior local",
  prepareReleaseId: "prior prepare",
  creatingLocalRelease: true,
};

const creationHref = incomingGroupMatchingHref(
  route.groupId,
  route.releaseId,
  route,
);
type EditorData = Extract<IncomingCreationResult, { kind: "editor" }>["editor"];
const editor: EditorData = {
  incomingLabel: "Incoming record",
  suggestedArtist: "Example Artist",
  suggestedTitle: "Example Record",
  artists: [],
  recordings: [],
  useGenreCatalog: () => ({
    catalog: {
      options: [],
      query: "",
      onQueryChange: () => undefined,
      loading: false,
      catalogError: "",
      onClearCatalogError: () => undefined,
      onRetryCatalog: () => undefined,
      catalogStatusLoading: false,
      catalogStatusError: "",
      onOpenCatalog: () => undefined,
      onRetryStatus: () => undefined,
    },
  }),
  checkRelease: async () => [
    {
      id: "result",
      title: "Existing Edition",
      artist: "Example Artist",
      provider: "MusicBrainz",
    },
  ],
  findRecordings: async () => [],
  findArtists: async () => [],
  saveArtist: ({ name }) => ({ id: "artist", provider: "Local", name }),
  saveRecording: ({ title }) => ({
    id: "recording",
    key: "key",
    provider: "Local",
    title,
  }),
};

function renderCreation(
  useCreationData: (request: { groupId: string }) => IncomingCreationResult,
) {
  window.history.replaceState(null, "", creationHref);
  return render(
    <IncomingCreationRouteOutlet
      route={route}
      data={{ locale: "en", useCreationData }}
    />,
  );
}

afterEach(() => window.history.replaceState(null, "", "#/"));

it.each([
  {
    selection: { kind: "local", id: "matched/local" },
    href: incomingGroupMatchingHref(route.groupId, undefined, {
      localReleaseId: "matched/local",
    }),
  },
  {
    selection: { kind: "prepare", id: "to prepare" },
    href: incomingGroupMatchingHref(route.groupId, route.releaseId, {
      prepareReleaseId: "to prepare",
    }),
  },
] satisfies {
  selection: IncomingCreationSelection;
  href: string;
}[])("routes an accepted $selection.kind lookup without giving the command route state", async ({
  selection,
  href,
}) => {
  const selectRelease = vi.fn(async () => selection);
  const read = vi.fn(
    (): IncomingCreationResult => ({
      kind: "editor",
      editor,
      useRelease: selectRelease,
      saveRelease: () => undefined,
    }),
  );
  renderCreation(read);
  fireEvent.click(screen.getByRole("button", { name: "Check editions" }));
  fireEvent.click(
    await screen.findByRole("button", { name: "Return with this edition" }),
  );
  await waitFor(() => expect(window.location.hash).toBe(href));
  expect(read).toHaveBeenCalledWith({ groupId: route.groupId });
  expect(selectRelease).toHaveBeenCalledExactlyOnceWith("result");
});

it("returns to incoming after confirmation and preserves the exact matching selector on cancel", async () => {
  const saveRelease = vi.fn(async () => "new local");
  const read = (): IncomingCreationResult => ({
    kind: "editor",
    editor: {
      ...editor,
      checkRelease: async () => [],
      groupDraft: {
        tracks: ["one", "two"].map((id) => ({
          id,
          recordingId: id,
          sourceName: `${id}.flac`,
          titleOverride: id,
          durationOverrideMs: 120000,
        })),
      },
    },
    useRelease: () => undefined,
    saveRelease,
  });
  const { unmount } = renderCreation(read);
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(window.location.hash).toBe(
    incomingGroupMatchingHref(route.groupId, route.releaseId, {
      localReleaseId: route.localReleaseId,
      prepareReleaseId: route.prepareReleaseId,
    }),
  );
  expect(saveRelease).not.toHaveBeenCalled();
  unmount();

  renderCreation(read);
  fireEvent.click(screen.getByRole("button", { name: "Check editions" }));
  fireEvent.click(
    await screen.findByRole("button", {
      name: "No suitable edition — continue",
    }),
  );
  fireEvent.click(screen.getByRole("button", { name: "Edit position 1" }));
  fireEvent.change(
    screen.getByRole("textbox", { name: "Title at this position" }),
    {
      target: { value: "Edited" },
    },
  );
  fireEvent.change(
    screen.getByRole("combobox", { name: "Position · Edited" }),
    { target: { value: "1" } },
  );
  fireEvent.click(
    screen.getByRole("button", { name: "Create release and pin Local" }),
  );
  await waitFor(() => expect(window.location.hash).toBe("#/incoming-groups"));
  expect(saveRelease).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({
      title: "Example Record",
      tracks: [
        expect.objectContaining({ id: "two" }),
        expect.objectContaining({
          id: "one",
          titleOverride: "Edited",
          sourceName: "one.flac",
        }),
      ],
    }),
  );
});

it.each([
  { failedCatalogs: ["Local"], hasMatch: true },
  { failedCatalogs: ["Local"], hasMatch: false },
  { failedCatalogs: [], hasMatch: false },
])("gates group creation after checking editions (failed=$failedCatalogs, match=$hasMatch)", async ({
  failedCatalogs,
  hasMatch,
}) => {
  renderCreation(() => ({
    kind: "editor",
    editor: {
      ...editor,
      groupDraft: {},
      failedCatalogs,
      checkRelease: hasMatch ? editor.checkRelease : async () => [],
    },
    useRelease: () => undefined,
    saveRelease: () => undefined,
  }));
  const next = { name: "No suitable edition — continue" };
  const empty = "No editions found for this search.";
  fireEvent.click(screen.getByRole("button", { name: "Check editions" }));
  if (!failedCatalogs.length) {
    expect(await screen.findByText(empty)).toBeVisible();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.getByRole("button", next)).toBeEnabled();
    return;
  }

  expect(await screen.findByRole("alert")).toHaveTextContent("Local");
  expect(screen.queryByText(empty)).toBeNull();
  expect(screen.queryByRole("button", next)).toBeNull();
  if (hasMatch) {
    expect(screen.getByText("Existing Edition")).toBeVisible();
    expect(
      screen.getByRole("button", { name: "Return with this edition" }),
    ).toBeEnabled();
  }
});

it("does not navigate on a delayed acceptance after leaving creation", async () => {
  let accept: (selection: IncomingCreationSelection) => void = () => undefined;
  const pending = new Promise<IncomingCreationSelection>((resolve) => {
    accept = resolve;
  });
  const selectRelease = vi.fn(() => pending);
  const { unmount } = renderCreation(() => ({
    kind: "editor",
    editor,
    useRelease: selectRelease,
    saveRelease: () => undefined,
  }));
  fireEvent.click(screen.getByRole("button", { name: "Check editions" }));
  fireEvent.click(
    await screen.findByRole("button", { name: "Return with this edition" }),
  );
  expect(selectRelease).toHaveBeenCalledOnce();
  unmount();
  window.history.replaceState(null, "", "#/incoming-groups");
  await act(async () => accept({ kind: "local", id: "late" }));
  expect(window.location.hash).toBe("#/incoming-groups");
});
