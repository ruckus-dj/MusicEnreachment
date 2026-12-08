import { fireEvent, render, screen } from "@testing-library/react";
import { useState } from "react";
import { expect, it } from "vitest";
import { createSettingsPanelOutlet } from "./SettingsPanelOutlet";

type TestModel = { label: string; onPress?: () => void };

const Outlet = createSettingsPanelOutlet(function TestView({
  label,
  onPress,
}: TestModel) {
  return (
    <button type="button" onClick={onPress}>
      {label}
    </button>
  );
});

function counterSource(identity: string) {
  return {
    key: identity,
    useModel: function useModel() {
      const [count, setCount] = useState(0);
      return {
        label: `${identity}: ${count}`,
        onPress: () => setCount((current) => current + 1),
      };
    },
  };
}

it("renders direct models and remounts readers only when their key changes", () => {
  const view = render(<Outlet source={{ label: "Direct" }} />);
  expect(screen.getByRole("button", { name: "Direct" })).toBeInTheDocument();

  view.rerender(<Outlet source={counterSource("first")} />);
  fireEvent.click(screen.getByRole("button", { name: "first: 0" }));
  view.rerender(<Outlet source={counterSource("first")} />);
  expect(screen.getByRole("button", { name: "first: 1" })).toBeInTheDocument();

  view.rerender(<Outlet source={counterSource("second")} />);
  expect(screen.getByRole("button", { name: "second: 0" })).toBeInTheDocument();
});
