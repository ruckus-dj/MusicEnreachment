import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { pushHashState } from "../../app/hashLocation";
import { type SetupLiveViewProps, SetupScreenView } from "./SetupScreenView";
import { setupMessage } from "./setupMessages";
import type {
  SetupLiveCommandContext,
  SetupLiveOutcome,
} from "./setupWorkflow";

type Workflow = SetupLiveViewProps["liveWorkflow"];
const readiness: Workflow["readiness"] = {
  toolsDirectorySaved: true,
  toolsInstalled: true,
  publicationSaved: true,
  publicationDirty: false,
  platformBlocked: false,
  toolsBlocked: false,
  metadataBusy: false,
  catalogReady: true,
  commandPending: false,
};

function setupProps(workflow: Partial<Workflow> = {}): SetupLiveViewProps {
  const noop = () => {};
  const browse = () => {
    throw new Error("Browsing is not part of this test");
  };
  const ignored = async (): Promise<SetupLiveOutcome> => ({ kind: "ignored" });
  return {
    locale: "en",
    directories: { locale: "en", kind: "tools", fields: [], browse },
    publication: {
      directory: { locale: "en", kind: "output", fields: [], browse },
      options: {
        locale: "en",
        format: "source",
        autoCompleteAlbums: false,
        removeSources: false,
        onFormat: noop,
        onAutoCompleteAlbums: noop,
        onRemoveSources: noop,
      },
      genres: { locale: "en", state: "ready", onLoad: noop },
    },
    liveWorkflow: {
      readiness,
      configurationIdentity: "rendered",
      onPersistStep: noop,
      saveToolsDirectory: ignored,
      verifyTools: ignored,
      savePublication: ignored,
      finish: ignored,
      recheck: ignored,
      ...workflow,
    },
  };
}

function setStep(step: string) {
  window.history.replaceState(null, "", `#/setup?step=${step}`);
}

afterEach(() => window.history.replaceState(null, "", "#/"));

it("clamps an uncommitted Summary link and mounts only the Publication reader", () => {
  setStep("summary");
  const props = setupProps({
    readiness: { ...readiness, publicationDirty: true },
  });
  const readGenres = vi.fn(() => ({
    locale: "en" as const,
    state: "ready" as const,
    onLoad: () => {},
  }));
  const readSummary = vi.fn(() => ({
    locale: "en" as const,
    status: { healthy: true, problems: [] },
    values: { publication: { directory: "/music", format: "source" } },
  }));
  render(
    <SetupScreenView
      {...props}
      publication={{ ...props.publication, genres: { useModel: readGenres } }}
      summary={{ useModel: readSummary }}
    />,
  );
  expect(window.location.hash).toBe("#/setup?step=publication");
  expect(readGenres).toHaveBeenCalled();
  expect(readSummary).not.toHaveBeenCalled();
});

it("keeps the admitted identity and replaces a stale Summary entry with feedback", async () => {
  setStep("publication");
  const finish = vi.fn(
    async (_context: SetupLiveCommandContext): Promise<SetupLiveOutcome> => ({
      kind: "catalog-outdated",
      feedback: setupMessage("genreCatalogOutdated"),
    }),
  );
  const props = setupProps({
    savePublication: async () => ({
      kind: "accepted",
      configurationIdentity: "admitted",
    }),
    finish,
  });
  const view = render(<SetupScreenView {...props} />);
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  await screen.findByRole("heading", { name: "Summary", level: 2 });
  view.rerender(
    <SetupScreenView
      {...props}
      liveWorkflow={{
        ...props.liveWorkflow,
        configurationIdentity: "newer",
        readiness: { ...readiness, publicationSaved: false },
      }}
    />,
  );
  const entries = window.history.length;
  fireEvent.click(screen.getByRole("button", { name: "Finish setup" }));
  expect(finish).toHaveBeenCalledWith(
    expect.objectContaining({ summaryIdentity: "admitted" }),
  );
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "no longer matches",
  );
  expect(window.location.hash).toBe("#/setup?step=publication");
  expect(window.history.length).toBe(entries);
});

it("discards a late command even after navigating away and back to the same hash", async () => {
  setStep("publication");
  let resolve!: (outcome: SetupLiveOutcome) => void;
  const savePublication = vi.fn(
    (_context: SetupLiveCommandContext) =>
      new Promise<SetupLiveOutcome>((done) => {
        resolve = done;
      }),
  );
  render(<SetupScreenView {...setupProps({ savePublication })} />);
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  const context = savePublication.mock.calls[0]?.[0];
  expect(context?.isCurrent()).toBe(true);
  act(() => {
    pushHashState("#/setup?step=tools");
    pushHashState("#/setup?step=publication");
  });
  expect(context?.isCurrent()).toBe(false);
  await act(async () =>
    resolve({ kind: "accepted", configurationIdentity: "stale" }),
  );
  await waitFor(() =>
    expect(window.location.hash).toBe("#/setup?step=publication"),
  );
  expect(
    screen.queryByRole("heading", { name: "Summary", level: 2 }),
  ).not.toBeInTheDocument();
});
