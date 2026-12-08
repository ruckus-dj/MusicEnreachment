import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { useState } from "react";
import { expect, it } from "vitest";
import { GenreMetadataEditorOutlet } from "../../../../ui/features/library/GenreMetadataEditorOutlet";
import { I18nProvider } from "../../demoPreferences";
import type { OriginalTrack } from "../catalogData";
import { useRecordingGenreEditorDemoProvider } from "./RecordingGenreEditor";

function Editor() {
  const [track, setTrack] = useState<OriginalTrack>({
    id: "position",
    recordingId: "recording",
    title: "Test track",
    position: 1,
    duration: null,
    artistId: null,
    sourceId: null,
    published: null,
    recordingGenreRefs: [{ name: "Rock" }, { id: "jazz", name: "Jazz" }],
  });
  return (
    <>
      <GenreMetadataEditorOutlet
        source={{
          key: track.recordingId ?? track.id,
          useModel(context) {
            return useRecordingGenreEditorDemoProvider(
              { track, genresLoaded: false, onRecordingChange: setTrack },
              context,
            );
          },
        }}
      />
      <output aria-label="Saved recording genres">
        {JSON.stringify(track.recordingGenreRefs)}
      </output>
    </>
  );
}

it("keeps demo changes local until Save and retains saved name-only references", async () => {
  localStorage.setItem("music-design-v2-language", "en");
  render(
    <I18nProvider>
      <Editor />
    </I18nProvider>,
  );
  const saved = screen.getByRole("status", { name: "Saved recording genres" });
  fireEvent.click(screen.getByRole("button", { name: "Edit" }));
  const remove = screen.getByRole("button", { name: "Remove Jazz" });
  fireEvent.click(remove);
  expect(saved).toHaveTextContent("Jazz");
  const save = screen.getByRole("button", { name: "Save" });
  save.focus();
  fireEvent.keyDown(save, { key: "Escape" });
  expect(screen.getByRole("button", { name: "Edit" })).toHaveFocus();
  expect(screen.getByText("Jazz")).toBeVisible();

  fireEvent.click(screen.getByRole("button", { name: "Edit" }));
  fireEvent.click(screen.getByRole("button", { name: "Remove Jazz" }));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(saved).toHaveTextContent('[{"name":"Rock"}]'));
  expect(screen.getByRole("button", { name: "Edit" })).toBeVisible();
});
