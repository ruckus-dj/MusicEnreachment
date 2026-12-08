import { render, screen } from "@testing-library/react";
import { expect, it } from "vitest";
import { MeloTroveUI } from "../ui/app/MeloTroveUI";
import { demoMeloTroveProvider } from "./demoProviderFixture";

it("renders the Operations screen from the demo data on a direct link", () => {
  window.history.replaceState(null, "", "#/operations");
  render(<MeloTroveUI provider={demoMeloTroveProvider} />);

  expect(
    screen.getByRole("heading", { name: "Текущие операции" }),
  ).toBeInTheDocument();
});
