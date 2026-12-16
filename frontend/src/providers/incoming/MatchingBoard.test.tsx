import { fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { I18nProvider, useI18n } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import {
  type MatchingBoardProps,
  MatchingBoard as MatchingBoardView,
} from "../../ui/features/matching/MatchingBoard";
import {
  matchingBoardAutomaticForRelease,
  matchingBoardSavedScore,
} from "../../ui/features/matching/scoring";
import type {
  MatchingWorkspaceAutomaticAssignments,
  MatchingWorkspaceSavedScores,
} from "../../ui/features/matching/types";
import { apiMatchingSources } from "./apiMatchingSources";
import { matchingBoardScoresFromCandidates } from "./MatchingBoard";

function MatchingBoard(props: Omit<MatchingBoardProps, "locale">) {
  const { locale } = useI18n();
  return <MatchingBoardView {...props} locale={locale} />;
}

const release = {
  provider_release_id: "release-1",
  release_id: "provider:release-1",
  title: "Album",
  tracklist_complete: true,
  positions: [
    {
      track_id: "track-1",
      medium: 0,
      position: 0,
      displayed_number: "1",
      recording_id: "recording-1",
      title: "First",
    },
    {
      track_id: "track-2",
      medium: 1,
      position: 0,
      displayed_number: "2",
      recording_id: "recording-2",
      title: "Second",
    },
  ],
};

const sources = [
  {
    id: "member-1",
    label: "member-1.flac",
    detail: "flac · 3:20",
    path: "album/01.flac",
  },
  {
    id: "member-2",
    label: "member-2.flac",
    detail: "flac · 3:40",
    path: "album/02.flac",
  },
  { id: "member-3", label: "member-3.flac" },
];

const automaticAssignments: MatchingWorkspaceAutomaticAssignments = {
  "release-1": {
    "member-1": "track-1",
    "member-2": "track-2",
  },
};

const savedScores: MatchingWorkspaceSavedScores = {
  "release-1": {
    "member-1": { "track-1": 0.87, "track-9": 0.88 },
    "member-2": { "track-2": 0.42 },
  },
  "release-other": {
    "member-1": { "track-2": 0.99 },
  },
};

beforeEach(() => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
});

afterEach(() => {
  vi.unstubAllGlobals();
});

function positionRow(title: string) {
  const row = screen.getByText(title).closest("li");
  if (!row) throw new Error(`Missing position row for ${title}`);
  return row;
}

it("shows manual assignments, saved automatic facts, and release-scoped scores", () => {
  const onInspectPosition = vi.fn();
  const onInspectSource = vi.fn();
  render(
    <I18nProvider>
      <MatchingBoard
        groupId="group-1"
        release={release}
        members={["member-1", "member-2", "member-3"]}
        sources={sources}
        assignments={{ "member-1": "track-2" }}
        automaticAssignments={automaticAssignments}
        savedScores={savedScores}
        onAssign={vi.fn()}
        onInspectPosition={onInspectPosition}
        onInspectSource={onInspectSource}
      />
    </I18nProvider>,
  );

  const first = positionRow("First");
  expect(within(first).getByText("Saved automatic")).toBeVisible();
  expect(within(first).getByText("score 87%")).toBeVisible();

  const second = positionRow("Second");
  expect(within(second).getByText("member-1.flac")).toBeVisible();
  expect(within(second).getByText("score 42%")).toBeVisible();
  expect(within(second).queryByText("score 99%")).toBeNull();
  expect(within(second).queryByText("score 88%")).toBeNull();
  expect(
    screen.getByRole("button", { name: "Select member-1.flac" }),
  ).toHaveAccessibleDescription(/Assigned.*Second/);

  fireEvent.click(
    within(first).getByRole("button", {
      name: "Inspect position Disc 1 · track 1 · First",
    }),
  );
  expect(onInspectPosition).toHaveBeenCalledWith("track-1");
  fireEvent.click(
    within(first).getByRole("button", { name: /Saved automatic/ }),
  );
  expect(onInspectSource).toHaveBeenCalledWith("member-1");
  expect(onInspectPosition).toHaveBeenLastCalledWith("track-1");
});

it("prefers paired inspection over the separate source and position handlers", () => {
  const onInspectPair = vi.fn();
  const onInspectPosition = vi.fn();
  const onInspectSource = vi.fn();
  render(
    <I18nProvider>
      <MatchingBoard
        groupId="group-1"
        release={release}
        members={["member-1", "member-2", "member-3"]}
        sources={sources}
        assignments={{}}
        automaticAssignments={automaticAssignments}
        onAssign={vi.fn()}
        onInspectPosition={onInspectPosition}
        onInspectSource={onInspectSource}
        onInspectPair={onInspectPair}
      />
    </I18nProvider>,
  );

  const first = positionRow("First");
  fireEvent.click(
    within(first).getByRole("button", { name: /Saved automatic/ }),
  );
  expect(onInspectPair).toHaveBeenCalledWith("member-1", "track-1");
  expect(onInspectSource).not.toHaveBeenCalled();
  expect(onInspectPosition).not.toHaveBeenCalled();
});

it("assigns from the free source rail without dragging", () => {
  const onAssign = vi.fn();
  const onUnassign = vi.fn();
  const { sources: taggedSources } = apiMatchingSources(
    ["member-2"],
    [
      {
        variant_id: "member-2",
        capture_analysis_id: "analysis-2",
        capture_identity: "capture-2",
        tags: {
          TITLE: ["Raw text"],
          artist: [" ", "Readable Artist"],
          ALBUM: ["Source Album"],
          YEAR: ["2006"],
          DISCNUMBER: ["2"],
          TRACKNUMBER: ["3"],
        },
        display_tags: { TITLE: [" Readable Title "], ALBUM: [" "] },
        locations: [
          {
            location_id: "location-2",
            relative_path: "album/02.flac",
            configured_path: "/inbox",
            inventory_path: "/inbox",
            root_id: "root-1",
            size_bytes: 100,
            mtime: "2026-01-01",
            technical_identity: "tech-2",
            work_id: "work-2",
          },
        ],
      },
    ],
    new Map(),
    "File",
  );
  render(
    <I18nProvider>
      <MatchingBoard
        groupId="group-1"
        release={release}
        members={["member-1", "member-2", "member-3"]}
        sources={[sources[0], ...taggedSources, sources[2]]}
        assignments={{ "member-1": "track-2" }}
        onAssign={onAssign}
        onUnassign={onUnassign}
      />
    </I18nProvider>,
  );

  const select = screen.getByRole("button", { name: "Select album/02.flac" });
  expect(select).toHaveAccessibleDescription("Unassigned");
  expect(select).toHaveTextContent(
    /2\.3.*Readable Title.*Readable Artist.*Source Album · 2006/,
  );
  expect(select).not.toHaveTextContent("Raw text");
  expect(within(select).getByText("Readable Title")).toBeVisible();
  const fallback = screen.getByRole("button", { name: "Select member-3.flac" });
  expect(fallback).toHaveTextContent("member-3.flac");
  const row = select.closest("li");
  if (!row) throw new Error("Missing source row");
  expect(select).toHaveAttribute("title", "album/02.flac");
  expect(select).toHaveAttribute("aria-pressed", "false");

  fireEvent.click(select);
  expect(select).toHaveAttribute("aria-pressed", "true");

  const second = positionRow("Second");
  fireEvent.click(
    within(second).getByRole("button", {
      name: "Inspect position Disc 2 · track 2 · Second",
    }),
  );
  fireEvent.click(
    screen.getByRole("button", {
      name: "Add album/02.flac to Disc 2 · track 2 · Second",
    }),
  );
  expect(onAssign).toHaveBeenCalledWith("member-2", "track-2");
  expect(select).toHaveAttribute("aria-pressed", "true");

  fireEvent.click(
    within(second).getByRole("button", {
      name: "Remove member-1.flac from Disc 2 · track 2 · Second",
    }),
  );
  expect(onUnassign).toHaveBeenCalledWith("member-1", "track-2");
});

it("sorts free files by disc and track tags, then toggles to file names", async () => {
  const sortableSources = [
    {
      id: "member-1",
      label: "Bravo.flac",
      fileName: "zulu.flac",
      discNumber: 1,
      trackNumber: 1,
    },
    {
      id: "member-2",
      label: "Alpha.flac",
      fileName: "mike.flac",
      discNumber: 1,
      trackNumber: 2,
    },
    {
      id: "member-3",
      label: "Delta.flac",
      fileName: "alpha.flac",
      discNumber: 2,
      trackNumber: 1,
    },
    { id: "member-4", label: "Assigned.flac", fileName: "assigned.flac" },
  ];
  render(
    <I18nProvider>
      <MatchingBoard
        groupId="group-1"
        release={release}
        // Provider order deliberately differs from every sort order.
        members={["member-2", "member-1", "member-3", "member-4"]}
        sources={sortableSources}
        assignments={{ "member-4": "track-2" }}
        onAssign={vi.fn()}
      />
    </I18nProvider>,
  );

  const rail = screen.getByRole("region", { name: /files/i });
  const railOrder = () =>
    within(rail)
      .getAllByRole("button", { name: /^Select / })
      .map((button) => button.getAttribute("aria-label"));

  // Default order is disc then track, not labels, provider order, or file names.
  expect(railOrder()).toEqual([
    "Select Bravo.flac",
    "Select Alpha.flac",
    "Select Delta.flac",
    "Select Assigned.flac",
  ]);

  const selected = screen.getByRole("button", { name: "Select Bravo.flac" });
  fireEvent.click(selected);
  expect(selected).toHaveAttribute("aria-pressed", "true");

  fireEvent.click(screen.getByRole("button", { name: /sort/i }));
  fireEvent.click(await screen.findByRole("option", { name: /name/i }));

  // Names come from the actual file name, not the display label.
  expect(railOrder()).toEqual([
    "Select Delta.flac",
    "Select Assigned.flac",
    "Select Alpha.flac",
    "Select Bravo.flac",
  ]);

  // Reordering keeps the free-file selection and the assigned position intact.
  expect(
    screen.getByRole("button", { name: "Select Bravo.flac" }),
  ).toHaveAttribute("aria-pressed", "true");
  expect(screen.getByRole("status")).toHaveTextContent("Select a position");
  expect(
    within(rail).getByRole("button", { name: "Select Assigned.flac" }),
  ).toHaveAccessibleDescription(/Assigned.*Second/);
  expect(
    within(positionRow("Second")).getByText("Assigned.flac"),
  ).toBeVisible();

  fireEvent.click(screen.getByRole("button", { name: /sort/i }));
  fireEvent.click(await screen.findByRole("option", { name: /disc.*track/i }));
  expect(railOrder()).toEqual([
    "Select Bravo.flac",
    "Select Alpha.flac",
    "Select Delta.flac",
    "Select Assigned.flac",
  ]);
  expect(
    screen.getByRole("button", { name: "Select Bravo.flac" }),
  ).toHaveAttribute("aria-pressed", "true");
});

it("keys saved scores by release, member, and track", () => {
  expect(
    matchingBoardSavedScore(savedScores, release, "member-1", "track-1"),
  ).toBe(0.87);
  expect(
    matchingBoardSavedScore(savedScores, release, "member-1", "track-2"),
  ).toBeUndefined();
  expect(
    matchingBoardSavedScore(savedScores, release, "member-1", "track-9"),
  ).toBe(0.88);
  expect(
    matchingBoardSavedScore(
      savedScores,
      { ...release, provider_release_id: "release-other" },
      "member-1",
      "track-2",
    ),
  ).toBe(0.99);

  // The parent's savedAutomaticAssignments helper returns release-scoped maps.
  const scopedAutomatic = { "member-1": "track-1" };
  const scopedScores = { "member-1": { "track-1": 0.87 } };
  expect(matchingBoardAutomaticForRelease(scopedAutomatic, release)).toEqual(
    scopedAutomatic,
  );
  expect(
    matchingBoardSavedScore(scopedScores, release, "member-1", "track-1"),
  ).toBe(0.87);
});

it("projects only selected-release candidate scores by member and track", () => {
  const scores = matchingBoardScoresFromCandidates(
    [
      {
        file_member_id: "member-1",
        release_id: "release-1",
        release_confidence: 0.8,
        edges: [],
        positions: [
          {
            track_id: "track-1",
            medium: 0,
            position: 0,
            assignment_confidence: 0.87,
          },
          {
            track_id: "track-9",
            medium: 0,
            position: 1,
            assignment_confidence: 0.88,
          },
        ],
      },
      {
        file_member_id: "member-1",
        release_id: "release-other",
        release_confidence: 0.9,
        edges: [],
        positions: [
          {
            track_id: "track-2",
            medium: 1,
            position: 0,
            assignment_confidence: 0.99,
          },
        ],
      },
      {
        file_member_id: "member-2",
        release_id: "release-1",
        release_confidence: 0.5,
        edges: [],
        positions: [{ track_id: "track-2", medium: 1, position: 0 }],
      },
    ],
    release,
  );
  expect(scores).toEqual({ "member-1": { "track-1": 0.87 } });
});
