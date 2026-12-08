import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { useState } from "react";
import { expect, it, vi } from "vitest";
import type { OperationProgressViewProps } from "./OperationProgressView";
import { SetupScreenView, type SetupScreenViewProps } from "./SetupScreenView";
import type { SetupInstallOutcome, SetupInstallPlan } from "./setupWorkflow";

const noop = () => {};
const browse: SetupScreenViewProps["directories"]["browse"] = () => {
  throw new Error("Browsing is not part of this test");
};

function setupView(step: number, tools: SetupScreenViewProps["tools"]) {
  return (
    <SetupScreenView
      locale="en"
      wizard={{ step, nextDisabled: false, onBack: noop, onNext: noop }}
      directories={{ locale: "en", kind: "tools", fields: [], browse }}
      publication={{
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
        genres: { locale: "en", state: "idle", onLoad: noop },
      }}
      tools={tools}
    />
  );
}

it("mounts nested tool reads only on the tools step and resets them by key", () => {
  const startRead = vi.fn((name: string) => name);
  function useOperationModel(name: string): OperationProgressViewProps {
    const [text] = useState(() => startRead(name));
    return { locale: "en", status: { text } };
  }

  function view(step: number, key: number, name: string) {
    return setupView(step, {
      useModel: () => ({
        locale: "en",
        operations: [
          {
            id: "read",
            source: { key, useModel: () => useOperationModel(name) },
          },
        ],
      }),
    });
  }

  const { rerender } = render(view(0, 0, "inactive"));
  expect(startRead).not.toHaveBeenCalled();

  rerender(view(1, 0, "first read"));
  expect(screen.getByText("first read")).toBeVisible();
  rerender(view(1, 0, "same identity"));
  expect(screen.getByText("first read")).toBeVisible();
  expect(startRead).toHaveBeenCalledTimes(1);

  rerender(view(1, 1, "keyed read"));
  expect(screen.getByText("keyed read")).toBeVisible();
  rerender(view(0, 1, "inactive again"));
  expect(screen.queryByText("keyed read")).not.toBeInTheDocument();
  expect(startRead).toHaveBeenCalledTimes(2);
  rerender(view(1, 1, "return read"));
  expect(screen.getByText("return read")).toBeVisible();
});

it("ignores superseded preflights and confirms the same reviewed plan object", async () => {
  const plan = Object.freeze({
    kind: "ffmpeg" as const,
    release: "8.0",
    executables: ["ffmpeg", "ffprobe"],
    conflicts: ["/srv/tools/ffmpeg"],
    token: "preflight-token",
  });
  let settlePreflight: (outcome: SetupInstallOutcome) => void = noop;
  const requestInstall = vi.fn(
    () =>
      new Promise<SetupInstallOutcome>((resolve) => {
        settlePreflight = resolve;
      }),
  );
  const confirmInstall = vi.fn((_plan: SetupInstallPlan) => ({
    kind: "started" as const,
  }));
  const view = (revision: string) =>
    setupView(1, {
      locale: "en",
      managed: {
        revision,
        cards: {
          tools: [
            {
              kind: "ffmpeg",
              state: "install",
              releases: [{ identity: plan.release }],
              selected: plan.release,
              onSelect: noop,
            },
          ],
        },
        requestInstall,
        confirmInstall,
      },
    });
  const { rerender } = render(view("a"));
  const install = () =>
    fireEvent.click(screen.getByRole("button", { name: "Install FFmpeg" }));
  install();
  rerender(view("b"));
  rerender(view("a"));
  await act(async () => settlePreflight({ kind: "conflicts", plan }));
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

  install();
  await act(async () => settlePreflight({ kind: "conflicts", plan }));
  const dialog = await screen.findByRole("dialog");
  expect(within(dialog).getByText(plan.conflicts[0])).toBeVisible();
  await act(async () =>
    fireEvent.click(
      within(dialog).getByRole("button", { name: "Confirm overwrite" }),
    ),
  );
  expect(confirmInstall.mock.calls[0]?.[0]).toBe(plan);
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
});
