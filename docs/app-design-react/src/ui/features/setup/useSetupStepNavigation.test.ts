import { act, renderHook, waitFor } from "@testing-library/react";
import { useState } from "react";
import { afterEach, expect, it, vi } from "vitest";
import { useSetupStepNavigation } from "./useSetupStepNavigation";

afterEach(() => window.history.replaceState(null, "", "#/"));

it("replaces a premature deep link and adopts a browser Back step", async () => {
  window.history.replaceState(null, "", "#/setup?step=summary");
  const entries = window.history.length;
  const { result } = renderHook(() => {
    const [persistedStep, onPersistStep] = useState(0);
    return {
      ...useSetupStepNavigation({ persistedStep, readyStep: 2, onPersistStep }),
      persistedStep,
    };
  });
  expect(result.current.step).toBe(2);
  expect(result.current.persistedStep).toBe(2);
  expect(window.location.hash).toBe("#/setup?step=publication");
  expect(window.history.length).toBe(entries);

  act(() => result.current.navigate(1));
  expect(result.current.step).toBe(1);
  expect(result.current.persistedStep).toBe(1);
  expect(window.history.length).toBe(entries + 1);
  act(() => window.history.back());
  await waitFor(() => expect(result.current.step).toBe(2));
  expect(result.current.persistedStep).toBe(2);
});

it("keeps an embedded wizard local", () => {
  window.history.replaceState(null, "", "#/setup?step=summary");
  const onPersistStep = vi.fn();
  const { result } = renderHook(() =>
    useSetupStepNavigation({ onPersistStep }),
  );
  act(() => result.current.navigate(1));
  expect(result.current.step).toBe(1);
  expect(onPersistStep).toHaveBeenCalledExactlyOnceWith(1);
  expect(window.location.hash).toBe("#/setup?step=summary");
});

it("uses the stored hint for a bare setup link and reconciles live readiness", () => {
  window.history.replaceState(null, "", "#/setup");
  const { result, rerender } = renderHook(
    (readyStep: number) =>
      useSetupStepNavigation({ persistedStep: 2, readyStep }),
    { initialProps: 3 },
  );
  expect(result.current.step).toBe(2);
  expect(window.location.hash).toBe("#/setup?step=publication");
  rerender(1);
  expect(result.current.step).toBe(1);
  expect(window.location.hash).toBe("#/setup?step=tools");
});
