import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { GenrePicker as LibraryGenrePicker } from "../../../../ui/features/library/GenrePicker";
import { I18nProvider } from "../../demoPreferences";
import { useGenrePickerDemoProvider } from "./useGenrePickerDemoProvider";

function GenrePicker(props: Parameters<typeof useGenrePickerDemoProvider>[0]) {
  const picker = useGenrePickerDemoProvider(props);
  return <LibraryGenrePicker {...picker} showLabel />;
}

it("retains a saved name-only genre when removing another selection", () => {
  localStorage.setItem("music-design-v2-language", "en");
  const onChange = vi.fn();
  render(
    <I18nProvider>
      <GenrePicker
        value={[{ name: "Rock" }, { id: "jazz", name: "Jazz" }]}
        options={[
          { id: "rock", name: "Rock" },
          { id: "jazz", name: "Jazz" },
        ]}
        loaded
        onChange={onChange}
      />
    </I18nProvider>,
  );
  fireEvent.click(screen.getByRole("button", { name: "Remove Jazz" }));
  expect(onChange).toHaveBeenCalledExactlyOnceWith([{ name: "Rock" }]);
});
