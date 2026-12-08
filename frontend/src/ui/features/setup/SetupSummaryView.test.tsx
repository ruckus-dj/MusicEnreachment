import { render, screen } from "@testing-library/react";
import { expect, it } from "vitest";
import { SetupSummaryView } from "./SetupSummaryView";
import { setupMessages } from "./setupMessages";

it("formats summary evidence without requiring host-owned labels", () => {
  const copy = setupMessages.en;
  render(
    <SetupSummaryView
      locale="en"
      status={{ healthy: true, problems: [] }}
      values={{
        publication: { directory: "/srv/music", format: "source" },
        tools: {
          ffmpeg: { state: "ready", version: "8.0" },
          fpcalc: { state: "unknown" },
        },
        metadata: {
          musicbrainz: { verified: true, endpoint: "https://music.example" },
          genreCatalogReady: true,
        },
      }}
    />,
  );
  expect(screen.getByText("Ready to use")).toBeVisible();
  expect(screen.getByText(copy.sourceFormatExplanation)).toBeVisible();
  expect(screen.getByText(`${copy.ready}8.0`)).toBeVisible();
  expect(screen.getByText(copy.unknownToolState)).toBeVisible();
  expect(
    screen.getByText(`${copy.connectionChecked}https://music.example`),
  ).toBeVisible();
  expect(screen.getByText(copy.genreCatalogLoaded)).toBeVisible();
});
