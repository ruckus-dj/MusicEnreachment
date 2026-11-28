import "@testing-library/jest-dom/vitest";
import { act, renderHook } from "@testing-library/react";
import { useState } from "react";
import { expect, it, vi } from "vitest";
import {
  type DemoReleaseCoverState,
  useReleaseCoverEditorDemoModel,
} from "./useReleaseCoverEditorDemoModel";

function useDemoCover(releaseId: string, initial: DemoReleaseCoverState) {
  const [state, setState] = useState(initial);
  const model = useReleaseCoverEditorDemoModel({
    releaseId,
    state,
    onChange: setState,
  });
  return { state, model };
}

it("stages candidate artwork and changes the current cover only on Apply", () => {
  const { result } = renderHook(() =>
    useDemoCover("north", { selected: { src: "/selected.webp" } }),
  );
  const candidate = result.current.model.source.candidates?.items[0];
  if (!candidate) throw new Error("missing demo cover candidate");

  act(() => result.current.model.source.candidates?.onSelect(candidate.id));

  expect(result.current.model.source.pending).toMatchObject({
    imageSrc: candidate.thumbnailSrc,
  });
  expect(result.current.state.selected).toEqual({ src: "/selected.webp" });
  expect(result.current.model.selectedImageSrc).toBe("/selected.webp");
  expect(result.current.model.source.applyDisabled).toBe(false);

  act(() => result.current.model.source.onApply());

  expect(result.current.model.source.pending).toBeUndefined();
  expect(result.current.state.selected).toEqual({
    src: candidate.thumbnailSrc,
  });
  expect(result.current.model.selectedImageSrc).toBe(candidate.thumbnailSrc);
  expect(result.current.model.source.applyDisabled).toBe(true);
});

it("keeps an uploaded File pending until the explicit Apply", () => {
  const createObjectURL = vi
    .spyOn(URL, "createObjectURL")
    .mockReturnValue("blob:cover");
  const revokeObjectURL = vi
    .spyOn(URL, "revokeObjectURL")
    .mockImplementation(() => undefined);
  const initial = { selected: { src: "/selected.webp" } };
  const { result } = renderHook(() => useDemoCover("north", initial));
  const file = new File(["cover"], "cover.png", {
    type: "image/png",
  });

  act(() => result.current.model.source.onFileChange(file));
  expect(result.current.model.source.savePendingDisabled).toBe(false);
  expect(result.current.model.source.applyDisabled).toBe(true);

  act(() => result.current.model.source.onSavePending());
  expect(result.current.state.selected).toEqual({ src: "/selected.webp" });
  expect(result.current.model.source.pending?.imageSrc).toBe("blob:cover");
  expect(result.current.model.source.applyDisabled).toBe(false);

  act(() => result.current.model.source.onApply());
  expect(result.current.state.selected?.file).toBe(file);
  expect(result.current.model.source.pending).toBeUndefined();
  createObjectURL.mockRestore();
  revokeObjectURL.mockRestore();
});

it("discards a preview on cancel and keeps the current cover", () => {
  const { result } = renderHook(() => useDemoCover("rooms", {}));
  const initialSrc = result.current.model.selectedImageSrc;
  const alternative = result.current.model.source.candidates?.items.find(
    (candidate) => candidate.thumbnailSrc !== initialSrc,
  );
  if (!alternative) throw new Error("missing alternate artwork");
  act(() => result.current.model.source.candidates?.onSelect(alternative.id));
  expect(result.current.model.source.pending?.imageSrc).toBe(
    alternative.thumbnailSrc,
  );
  expect(result.current.state).toEqual({});

  act(() => result.current.model.source.onDismiss?.());
  expect(result.current.model.source.pending).toBeUndefined();
  expect(result.current.model.selectedImageSrc).toBe(initialSrc);
  expect(result.current.model.source.applyDisabled).toBe(true);
});
