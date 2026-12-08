import { act, fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { SettingsProvidersPanel } from "./SettingsProvidersPanel";

it("keeps a rejected key and does not clear a newer draft on acceptance", async () => {
  let settle: (accepted: boolean) => void = () => {};
  const save = vi.fn(
    () =>
      new Promise<boolean>((resolve) => {
        settle = resolve;
      }),
  );
  render(
    <SettingsProvidersPanel
      locale="en"
      snapshot={{
        busy: false,
        acoustID: { hasKey: false },
        musicBrainz: {
          mode: "public",
          baseURL: "",
          throttle: false,
          delaySeconds: "",
          metadataInterval: "336",
          verifiedAt: null,
          dirty: false,
        },
        lrclib: { enabled: true, dirty: false },
      }}
      actions={{
        onSaveAcoustIDApplicationKey: save,
        onDeleteAcoustIDApplicationKey: () => false,
        onMusicBrainzModeChange: () => {},
        onMusicBrainzBaseURLChange: () => {},
        onMusicBrainzThrottleChange: () => {},
        onMusicBrainzDelaySecondsChange: () => {},
        onMusicBrainzMetadataIntervalChange: () => {},
        onSaveAndCheckMusicBrainz: () => {},
        onLrclibEnabledChange: () => {},
      }}
    />,
  );
  const key = screen.getByLabelText("AcoustID application key");
  const submit = screen.getByRole("button", { name: "Save AcoustID key" });
  fireEvent.change(key, { target: { value: "first" } });
  fireEvent.click(submit);
  expect(save).toHaveBeenLastCalledWith("first");
  await act(async () => settle(false));
  expect(key).toHaveValue("first");

  fireEvent.click(submit);
  fireEvent.change(key, { target: { value: "newer" } });
  await act(async () => settle(true));
  expect(key).toHaveValue("newer");

  fireEvent.click(submit);
  expect(save).toHaveBeenLastCalledWith("newer");
  await act(async () => settle(true));
  expect(key).toHaveValue("");
});
