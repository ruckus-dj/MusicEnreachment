import { act, fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import type {
  SettingsGuardedNavigation,
  SettingsGuardedSaveEvent,
  SettingsGuardedSaveOutcome,
} from "./settingsInteractions";
import { useGuardedSettingsNavigation } from "./useGuardedSettingsNavigation";

function Guard({ model }: { model: SettingsGuardedNavigation }) {
  const guard = useGuardedSettingsNavigation(model);
  return (
    <>
      <a href="#/library">Library</a>
      <a href="#/operations">Operations</a>
      {guard.attempt && (
        <section aria-label={`Leave for ${guard.attempt.to}`}>
          <button type="button" onClick={guard.stay}>
            Stay
          </button>
          <button type="button" onClick={guard.save}>
            Save
          </button>
          <button type="button" onClick={guard.discardDraft}>
            Discard
          </button>
          {guard.feedback && <p role="alert">{String(guard.feedback)}</p>}
        </section>
      )}
    </>
  );
}

function renderGuard(overrides: Partial<SettingsGuardedNavigation> = {}) {
  let attemptId: number | undefined;
  let listener: ((event: SettingsGuardedSaveEvent) => void) | undefined;
  const model = {
    dirty: vi.fn(() => true),
    onAttemptChange: (id?: number) => {
      attemptId = id;
    },
    keepDraft: vi.fn(() => true),
    discardDraft: vi.fn(() => true),
    save: vi.fn(
      async (): Promise<SettingsGuardedSaveOutcome> => ({
        status: "confirmation_pending",
      }),
    ),
    subscribe: vi.fn((receive: (event: SettingsGuardedSaveEvent) => void) => {
      listener = receive;
      return () => {
        listener = undefined;
      };
    }),
    ...overrides,
  };
  render(<Guard model={model} />);
  return {
    ...model,
    attemptId: () => attemptId,
    publish: (event: SettingsGuardedSaveEvent) => act(() => listener?.(event)),
  };
}

beforeEach(() => {
  window.history.replaceState(null, "", "#/settings");
});

it("ignores an older attempt's save and confirmation outcomes", async () => {
  let resolveSave: ((outcome: SettingsGuardedSaveOutcome) => void) | undefined;
  const dirty = vi.fn(() => true);
  const guard = renderGuard({
    dirty,
    save: () =>
      new Promise((resolve) => {
        resolveSave = resolve;
      }),
  });
  fireEvent.click(screen.getByRole("link", { name: "Library" }));
  const first = guard.attemptId();
  if (first === undefined)
    throw new Error("Library navigation was not blocked");
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  fireEvent.click(screen.getByRole("link", { name: "Operations" }));
  const second = guard.attemptId();
  if (second === undefined || second === first)
    throw new Error("Operations navigation was not blocked");

  await act(async () =>
    resolveSave?.({ status: "failed", message: "old save" }),
  );
  guard.publish({
    attemptId: first,
    outcome: { status: "invalid", message: "old confirmation" },
  });
  dirty.mockReturnValue(false);
  guard.publish({ attemptId: first, outcome: { status: "saved" } });

  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  expect(
    screen.getByRole("region", { name: "Leave for #/operations" }),
  ).toBeVisible();
  expect(window.location.hash).toBe("#/settings");

  guard.publish({ attemptId: second, outcome: { status: "saved" } });
  expect(window.location.hash).toBe("#/operations");
  expect(screen.queryByRole("region")).not.toBeInTheDocument();
});

it("restores a discarded draft if a new browser destination superseded leave", () => {
  let persisted: string | null = "draft";
  renderGuard({
    keepDraft: () => {
      persisted = "draft";
      return true;
    },
    discardDraft: () => {
      persisted = null;
      return true;
    },
  });
  act(() => {
    window.history.pushState(null, "", "#/library");
    window.dispatchEvent(new HashChangeEvent("hashchange"));
  });
  expect(
    screen.getByRole("region", { name: "Leave for #/library" }),
  ).toBeVisible();

  // The confirmation runs before the queued hashchange for the newer entry.
  window.history.pushState(null, "", "#/operations");
  fireEvent.click(screen.getByRole("button", { name: "Discard" }));
  expect(persisted).toBe("draft");
  expect(
    screen.getByRole("region", { name: "Leave for #/operations" }),
  ).toBeVisible();

  fireEvent.click(screen.getByRole("button", { name: "Discard" }));
  expect(persisted).toBeNull();
  expect(window.location.hash).toBe("#/operations");
  expect(screen.queryByRole("region")).not.toBeInTheDocument();
});
