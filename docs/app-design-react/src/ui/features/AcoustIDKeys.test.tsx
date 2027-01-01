import { act, fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { AcoustIDKeys, type AcoustIDResult } from "./AcoustIDKeys";

it("keeps a rejected key and does not clear a newer draft on acceptance", async () => {
  let settle: (result: AcoustIDResult) => void = () => {};
  const write = vi.fn(
    () =>
      new Promise<AcoustIDResult>((resolve) => {
        settle = resolve;
      }),
  );
  render(
    <AcoustIDKeys
      locale="en"
      model={{ hasApplication: true, hasUser: true, verified: true, write }}
    />,
  );
  const key = screen.getByLabelText("AcoustID application key");
  const user = screen.getByLabelText("AcoustID user key");
  const submit = screen.getByRole("button", { name: "Save AcoustID keys" });
  expect(user).toHaveAttribute("type", "password");
  expect(screen.getByText("AcoustID keys verified.")).toBeInTheDocument();
  fireEvent.change(key, { target: { value: "first" } });
  expect(screen.queryByText("AcoustID keys verified.")).toBeNull();
  fireEvent.click(submit);
  expect(write).toHaveBeenLastCalledWith({ application_key: "first" });
  await act(async () => settle("rejected"));
  expect(key).toHaveValue("first");

  fireEvent.click(submit);
  fireEvent.change(key, { target: { value: "newer" } });
  await act(async () => settle("saved"));
  expect(key).toHaveValue("newer");

  fireEvent.click(submit);
  expect(write).toHaveBeenLastCalledWith({ application_key: "newer" });
  await act(async () => settle("saved"));
  expect(key).toHaveValue("");
});
