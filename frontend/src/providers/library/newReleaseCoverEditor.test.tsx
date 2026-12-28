import "@testing-library/jest-dom/vitest";
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { useState } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type {
  ReleaseCoverPositionOperation,
  ReleaseCoverSummary,
} from "../../api/generated/client.schemas";
import { I18nProvider } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { nextResponse, server } from "../../test/server";
import {
  ReleaseCoverEditorDialog,
  ReleaseCoverEditorOutlet,
  ReleaseCoverEditorTrigger,
} from "../../ui/features/library/ReleaseCoverEditorOutlet";
import { useReleaseCoverEditorModel } from "./newReleaseCoverEditor";

const releaseID = "release-1";
const releaseTitle = "Test release";
const candidateThumbnail =
  "/api/library/releases/release-1/cover/candidates/front.jpg";
const galleryPath = "*/api/library/releases/:releaseId/cover/gallery";
const retryGalleryPath = `${galleryPath}/retry`;
const editionMBID = "9c550535-e542-40e9-a219-8b873469835f";
const relinkedMBID = "ca85a218-f1cf-4e8f-a5c6-fa70b83ca279";

function coverSummary(
  overrides: Partial<ReleaseCoverSummary> = {},
): ReleaseCoverSummary {
  return {
    release_id: releaseID,
    revision: 1,
    mode: "automatic",
    ...overrides,
  };
}

function renderEditor(epoch?: string, releaseMBID?: string) {
  const onOperationsAdmitted = vi.fn();
  const onAuthorityConflict = vi.fn();
  const onCoverSnapshot = vi.fn();
  const tree = (releaseMBID?: string) => (
    <I18nProvider>
      <ReleaseCoverEditorOutlet
        source={{
          key: releaseID,
          useModel() {
            return useReleaseCoverEditorModel({
              releaseId: releaseID,
              releaseMBID,
              epoch,
              onOperationsAdmitted,
              onAuthorityConflict,
              onCoverSnapshot,
            });
          },
        }}
      >
        <ReleaseCoverEditorTrigger
          locale="en"
          title={releaseTitle}
          artwork={{ imageAlt: "Test release cover" }}
        />
        <ReleaseCoverEditorDialog locale="en" releaseTitle={releaseTitle} />
      </ReleaseCoverEditorOutlet>
    </I18nProvider>
  );
  const view = render(tree(releaseMBID));
  return {
    ...view,
    onOperationsAdmitted,
    onAuthorityConflict,
    onCoverSnapshot,
    relink: (mbid: string) => view.rerender(tree(mbid)),
  };
}

async function openEditor() {
  fireEvent.click(
    screen.getByRole("button", {
      name: `Change release cover: ${releaseTitle}`,
    }),
  );
  return screen.findByRole("dialog", {
    name: `Release cover: ${releaseTitle}`,
  });
}

/** Simulates a release host that refreshes the publication epoch on conflict. */
function EpochRefreshEditor({
  onAuthorityConflict,
  onOperationsAdmitted,
  onCoverSnapshot,
}: {
  onAuthorityConflict: () => void;
  onOperationsAdmitted: (operations: ReleaseCoverPositionOperation[]) => void;
  onCoverSnapshot: (releaseId: string, selectedGeneration?: string) => void;
}) {
  const [epoch, setEpoch] = useState("epoch-1");
  return (
    <I18nProvider>
      <ReleaseCoverEditorOutlet
        source={{
          key: releaseID,
          useModel() {
            return useReleaseCoverEditorModel({
              releaseId: releaseID,
              epoch,
              onOperationsAdmitted,
              onAuthorityConflict: () => {
                onAuthorityConflict();
                setEpoch("epoch-2");
              },
              onCoverSnapshot,
            });
          },
        }}
      >
        <ReleaseCoverEditorTrigger
          locale="en"
          title={releaseTitle}
          artwork={{ imageAlt: "Test release cover" }}
        />
        <ReleaseCoverEditorDialog locale="en" releaseTitle={releaseTitle} />
      </ReleaseCoverEditorOutlet>
    </I18nProvider>
  );
}

function candidateHandler() {
  return http.get("*/api/library/releases/:releaseId/cover/candidates", () =>
    HttpResponse.json({
      items: [
        {
          id: "candidate-front",
          front: true,
          back: false,
          types: ["Front"],
          comment: "Front cover",
          thumbnail_url: candidateThumbnail,
        },
      ],
    }),
  );
}

function batch(revision: number, selectedGeneration: string) {
  return {
    release_id: releaseID,
    revision,
    selected_generation: selectedGeneration,
    operations: [
      {
        position_id: "position-1",
        operation_id: "operation-1",
        candidate_generation: selectedGeneration,
      },
    ],
  };
}

beforeEach(() => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
  server.use(
    http.get(galleryPath, () =>
      HttpResponse.json({
        status: "unlisted",
        items: [],
      }),
    ),
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

it("previews candidate artwork without persisting it and applies only on confirmation", async () => {
  const selectBodies: unknown[] = [];
  const applyBodies: unknown[] = [];
  let coverReads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () => {
      coverReads += 1;
      if (coverReads === 1)
        return HttpResponse.json(
          coverSummary({
            selected_generation: "current-generation",
            selected_mime: "image/png",
            selected_sha256: "f".repeat(64),
          }),
        );
      return HttpResponse.json(
        coverSummary({
          revision: 3,
          mode: "manual",
          selected_generation: "candidate-generation",
          selected_mime: "image/jpeg",
          selected_sha256: "a".repeat(64),
        }),
      );
    }),
    candidateHandler(),
    http.post(
      "*/api/library/releases/:releaseId/cover/candidates/:imageId/select",
      async ({ request }) => {
        selectBodies.push(await request.json());
        return HttpResponse.json(
          coverSummary({
            revision: 2,
            mode: "manual",
            pending_generation: "candidate-generation",
            pending_mime: "image/jpeg",
            pending_sha256: "a".repeat(64),
          }),
        );
      },
    ),
    http.post(
      "*/api/library/releases/:releaseId/cover/apply",
      async ({ request }) => {
        applyBodies.push(await request.json());
        return HttpResponse.json(batch(3, "candidate-generation"), {
          status: 202,
        });
      },
    ),
  );

  const test = renderEditor("epoch-1");
  await openEditor();
  const candidate = await screen.findByRole("button", {
    name: "Select artwork: Front, Front cover",
  });
  fireEvent.click(candidate);

  expect(
    screen.getByRole("img", { name: "Pending release cover" }),
  ).toHaveAttribute("src", candidateThumbnail);
  expect(screen.getByRole("button", { name: "Apply" })).toBeEnabled();
  expect(selectBodies).toEqual([]);
  expect(applyBodies).toEqual([]);
  await waitFor(() =>
    expect(test.onCoverSnapshot).toHaveBeenLastCalledWith(
      releaseID,
      "current-generation",
    ),
  );

  fireEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(
    await screen.findByText(
      "Application started for 1 published tracks. Current covers will update only after publication validation.",
    ),
  ).toBeVisible();
  expect(selectBodies).toEqual([{ expected_revision: 1 }]);
  expect(applyBodies).toEqual([
    {
      expected_epoch: "epoch-1",
      expected_revision: 2,
      expected_pending_generation: "candidate-generation",
    },
  ]);
  expect(test.onOperationsAdmitted).toHaveBeenCalledWith([
    {
      position_id: "position-1",
      operation_id: "operation-1",
      candidate_generation: "candidate-generation",
    },
  ]);
  await waitFor(() =>
    expect(test.onCoverSnapshot).toHaveBeenLastCalledWith(
      releaseID,
      "candidate-generation",
    ),
  );
  expect(screen.queryByText("Pending cover — not applied yet")).toBeNull();
  expect(
    screen.getByRole("img", { name: "Current release cover" }),
  ).toHaveAttribute("src", expect.stringContaining("candidate-generation"));
});

it("keeps an uploaded file local until Apply stages it before applying", async () => {
  vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:cover-preview");
  vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => undefined);
  const saveBodies: unknown[] = [];
  const applyBodies: unknown[] = [];
  let coverReads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () => {
      coverReads += 1;
      if (coverReads === 1) return HttpResponse.json(coverSummary());
      return HttpResponse.json(
        coverSummary({
          revision: 3,
          mode: "manual",
          selected_generation: "uploaded-generation",
          selected_mime: "image/png",
          selected_sha256: "b".repeat(64),
        }),
      );
    }),
    candidateHandler(),
    http.patch(
      "*/api/library/releases/:releaseId/cover",
      async ({ request }) => {
        saveBodies.push(await request.json());
        return HttpResponse.json(
          coverSummary({
            revision: 2,
            mode: "manual",
            pending_generation: "uploaded-generation",
            pending_mime: "image/png",
            pending_sha256: "b".repeat(64),
          }),
        );
      },
    ),
    http.post(
      "*/api/library/releases/:releaseId/cover/apply",
      async ({ request }) => {
        applyBodies.push(await request.json());
        return HttpResponse.json(batch(3, "uploaded-generation"), {
          status: 202,
        });
      },
    ),
  );

  const test = renderEditor("epoch-1");
  await openEditor();
  const bytes = new Uint8Array([1, 2, 3]);
  const file = new File([bytes], "cover.png", { type: "image/png" });
  Object.defineProperty(file, "arrayBuffer", {
    value: async () => bytes.buffer,
  });
  fireEvent.change(screen.getByLabelText("Choose PNG or JPEG"), {
    target: { files: [file] },
  });
  fireEvent.click(screen.getByRole("button", { name: "Upload cover" }));

  expect(
    screen.getByRole("img", { name: "Pending release cover" }),
  ).toHaveAttribute("src", "blob:cover-preview");
  expect(saveBodies).toEqual([]);
  expect(applyBodies).toEqual([]);

  fireEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(
    await screen.findByText(
      "Application started for 1 published tracks. Current covers will update only after publication validation.",
    ),
  ).toBeVisible();
  expect(saveBodies).toEqual([
    {
      expected_revision: 1,
      image: "AQID",
      mime: "image/png",
    },
  ]);
  expect(applyBodies).toEqual([
    {
      expected_epoch: "epoch-1",
      expected_revision: 2,
      expected_pending_generation: "uploaded-generation",
    },
  ]);
  await waitFor(() =>
    expect(test.onCoverSnapshot).toHaveBeenLastCalledWith(
      releaseID,
      "uploaded-generation",
    ),
  );
});

it("refreshes after an upload conflict and restages on the refreshed revision", async () => {
  vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:cover-preview");
  vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => undefined);
  const saveBodies: unknown[] = [];
  const applyBodies: unknown[] = [];
  let coverReads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () => {
      coverReads += 1;
      if (coverReads === 1) return HttpResponse.json(coverSummary());
      if (coverReads === 2)
        return HttpResponse.json(coverSummary({ revision: 2, mode: "manual" }));
      return HttpResponse.json(
        coverSummary({
          revision: 4,
          mode: "manual",
          selected_generation: "uploaded-generation",
          selected_mime: "image/png",
          selected_sha256: "b".repeat(64),
        }),
      );
    }),
    candidateHandler(),
    http.patch(
      "*/api/library/releases/:releaseId/cover",
      async ({ request }) => {
        saveBodies.push(await request.json());
        if (saveBodies.length === 1)
          return HttpResponse.json(
            { detail: "library release cover revision conflict" },
            { status: 409 },
          );
        return HttpResponse.json(
          coverSummary({
            revision: 3,
            mode: "manual",
            pending_generation: "uploaded-generation",
            pending_mime: "image/png",
            pending_sha256: "b".repeat(64),
          }),
        );
      },
    ),
    http.post(
      "*/api/library/releases/:releaseId/cover/apply",
      async ({ request }) => {
        applyBodies.push(await request.json());
        return HttpResponse.json(batch(4, "uploaded-generation"), {
          status: 202,
        });
      },
    ),
  );

  renderEditor("epoch-1");
  await openEditor();
  const bytes = new Uint8Array([1, 2, 3]);
  const file = new File([bytes], "cover.png", { type: "image/png" });
  Object.defineProperty(file, "arrayBuffer", {
    value: async () => bytes.buffer,
  });
  fireEvent.change(screen.getByLabelText("Choose PNG or JPEG"), {
    target: { files: [file] },
  });
  fireEvent.click(screen.getByRole("button", { name: "Upload cover" }));
  fireEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(
    await screen.findByText(
      "The cover changed since the artwork list loaded. The cover state was refreshed; select the artwork again.",
    ),
  ).toBeVisible();
  expect(saveBodies).toEqual([
    { expected_revision: 1, image: "AQID", mime: "image/png" },
  ]);
  expect(applyBodies).toEqual([]);
  expect(screen.getByRole("button", { name: "Apply" })).toBeEnabled();

  fireEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(
    await screen.findByText(
      "Application started for 1 published tracks. Current covers will update only after publication validation.",
    ),
  ).toBeVisible();
  expect(saveBodies).toEqual([
    { expected_revision: 1, image: "AQID", mime: "image/png" },
    { expected_revision: 2, image: "AQID", mime: "image/png" },
  ]);
  expect(applyBodies).toEqual([
    {
      expected_epoch: "epoch-1",
      expected_revision: 3,
      expected_pending_generation: "uploaded-generation",
    },
  ]);
});

it("applies an existing pending cover without restaging it", async () => {
  const applyBodies: unknown[] = [];
  const saveRequests = vi.fn();
  const selectRequests = vi.fn();
  let coverReads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () => {
      coverReads += 1;
      if (coverReads === 1)
        return HttpResponse.json(
          coverSummary({
            revision: 5,
            mode: "manual",
            selected_generation: "current-generation",
            pending_generation: "prior-pending-generation",
            pending_mime: "image/jpeg",
            pending_sha256: "c".repeat(64),
          }),
        );
      return HttpResponse.json(
        coverSummary({
          revision: 6,
          mode: "manual",
          selected_generation: "prior-pending-generation",
        }),
      );
    }),
    candidateHandler(),
    http.patch("*/api/library/releases/:releaseId/cover", () => {
      saveRequests();
      return HttpResponse.json(coverSummary());
    }),
    http.post(
      "*/api/library/releases/:releaseId/cover/candidates/:imageId/select",
      () => {
        selectRequests();
        return HttpResponse.json(coverSummary());
      },
    ),
    http.post(
      "*/api/library/releases/:releaseId/cover/apply",
      async ({ request }) => {
        applyBodies.push(await request.json());
        return HttpResponse.json(batch(6, "prior-pending-generation"), {
          status: 202,
        });
      },
    ),
  );

  renderEditor("epoch-1");
  await openEditor();

  expect(
    await screen.findByRole("img", { name: "Pending release cover" }),
  ).toHaveAttribute("src", expect.stringContaining("prior-pending-generation"));
  fireEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(
    await screen.findByText(
      "Application started for 1 published tracks. Current covers will update only after publication validation.",
    ),
  ).toBeVisible();
  expect(applyBodies).toEqual([
    {
      expected_epoch: "epoch-1",
      expected_revision: 5,
      expected_pending_generation: "prior-pending-generation",
    },
  ]);
  expect(saveRequests).not.toHaveBeenCalled();
  expect(selectRequests).not.toHaveBeenCalled();
});

it("discards a local draft on dismissal without changing the cover", async () => {
  const selectRequests = vi.fn();
  const applyRequests = vi.fn();
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () =>
      HttpResponse.json(
        coverSummary({
          selected_generation: "current-generation",
          selected_mime: "image/png",
          selected_sha256: "f".repeat(64),
        }),
      ),
    ),
    candidateHandler(),
    http.post(
      "*/api/library/releases/:releaseId/cover/candidates/:imageId/select",
      () => {
        selectRequests();
        return HttpResponse.json(coverSummary());
      },
    ),
    http.post("*/api/library/releases/:releaseId/cover/apply", () => {
      applyRequests();
      return HttpResponse.json(batch(2, "candidate-generation"), {
        status: 202,
      });
    }),
  );

  renderEditor("epoch-1");
  await openEditor();
  fireEvent.click(
    await screen.findByRole("button", {
      name: "Select artwork: Front, Front cover",
    }),
  );
  expect(
    screen.getByRole("img", { name: "Pending release cover" }),
  ).toHaveAttribute("src", candidateThumbnail);

  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

  fireEvent.click(
    screen.getByRole("button", {
      name: `Change release cover: ${releaseTitle}`,
    }),
  );
  await screen.findByRole("dialog", {
    name: `Release cover: ${releaseTitle}`,
  });
  expect(screen.queryByText("Pending cover — not applied yet")).toBeNull();
  expect(
    screen.getByRole("img", { name: "Current release cover" }),
  ).toHaveAttribute("src", expect.stringContaining("current-generation"));
  expect(selectRequests).not.toHaveBeenCalled();
  expect(applyRequests).not.toHaveBeenCalled();
});

it("refreshes after a staging conflict and never applies the previous pending cover", async () => {
  const selectBodies: unknown[] = [];
  const applyBodies: unknown[] = [];
  let coverReads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () => {
      coverReads += 1;
      if (coverReads === 1) return HttpResponse.json(coverSummary());
      if (coverReads === 2)
        return HttpResponse.json(
          coverSummary({
            revision: 2,
            mode: "manual",
            pending_generation: "server-pending-generation",
            pending_mime: "image/jpeg",
            pending_sha256: "d".repeat(64),
          }),
        );
      return HttpResponse.json(
        coverSummary({
          revision: 4,
          mode: "manual",
          selected_generation: "candidate-generation",
          selected_mime: "image/jpeg",
          selected_sha256: "e".repeat(64),
        }),
      );
    }),
    candidateHandler(),
    http.post(
      "*/api/library/releases/:releaseId/cover/candidates/:imageId/select",
      async ({ request }) => {
        selectBodies.push(await request.json());
        if (selectBodies.length === 1)
          return HttpResponse.json(
            { detail: "library release cover revision conflict" },
            { status: 409 },
          );
        return HttpResponse.json(
          coverSummary({
            revision: 3,
            mode: "manual",
            pending_generation: "candidate-generation",
            pending_mime: "image/jpeg",
            pending_sha256: "e".repeat(64),
          }),
        );
      },
    ),
    http.post(
      "*/api/library/releases/:releaseId/cover/apply",
      async ({ request }) => {
        applyBodies.push(await request.json());
        return HttpResponse.json(batch(4, "candidate-generation"), {
          status: 202,
        });
      },
    ),
  );

  renderEditor("epoch-1");
  await openEditor();
  const candidate = await screen.findByRole("button", {
    name: "Select artwork: Front, Front cover",
  });
  fireEvent.click(candidate);
  fireEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(
    await screen.findByText(
      "The cover changed since the artwork list loaded. The cover state was refreshed; select the artwork again.",
    ),
  ).toBeVisible();
  expect(selectBodies).toEqual([{ expected_revision: 1 }]);
  expect(applyBodies).toEqual([]);
  expect(
    screen.getByRole("img", { name: "Pending release cover" }),
  ).toHaveAttribute("src", candidateThumbnail);

  fireEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(
    await screen.findByText(
      "Application started for 1 published tracks. Current covers will update only after publication validation.",
    ),
  ).toBeVisible();
  expect(selectBodies).toEqual([
    { expected_revision: 1 },
    { expected_revision: 2 },
  ]);
  expect(applyBodies).toEqual([
    {
      expected_epoch: "epoch-1",
      expected_revision: 3,
      expected_pending_generation: "candidate-generation",
    },
  ]);
});

it("keeps a staged cover for a second Apply when apply admission fails", async () => {
  const selectBodies: unknown[] = [];
  const applyBodies: unknown[] = [];
  let applyAttempts = 0;
  let coverReads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () => {
      coverReads += 1;
      if (coverReads === 1) return HttpResponse.json(coverSummary());
      if (coverReads === 2)
        return HttpResponse.json(
          coverSummary({
            revision: 2,
            mode: "manual",
            pending_generation: "staged-generation",
            pending_mime: "image/jpeg",
            pending_sha256: "a".repeat(64),
          }),
        );
      return HttpResponse.json(
        coverSummary({
          revision: 3,
          mode: "manual",
          selected_generation: "staged-generation",
          selected_mime: "image/jpeg",
          selected_sha256: "a".repeat(64),
        }),
      );
    }),
    candidateHandler(),
    http.post(
      "*/api/library/releases/:releaseId/cover/candidates/:imageId/select",
      async ({ request }) => {
        selectBodies.push(await request.json());
        return HttpResponse.json(
          coverSummary({
            revision: 2,
            mode: "manual",
            pending_generation: "staged-generation",
            pending_mime: "image/jpeg",
            pending_sha256: "a".repeat(64),
          }),
        );
      },
    ),
    http.post(
      "*/api/library/releases/:releaseId/cover/apply",
      async ({ request }) => {
        applyBodies.push(await request.json());
        applyAttempts += 1;
        if (applyAttempts === 1)
          return HttpResponse.json(
            {
              detail:
                "library release cover or publication changed; refresh and retry",
            },
            { status: 409 },
          );
        return HttpResponse.json(batch(3, "staged-generation"), {
          status: 202,
        });
      },
    ),
  );

  const test = renderEditor("epoch-1");
  await openEditor();
  fireEvent.click(
    await screen.findByRole("button", {
      name: "Select artwork: Front, Front cover",
    }),
  );
  fireEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(
    await screen.findByText(
      "library release cover or publication changed; refresh and retry",
    ),
  ).toBeVisible();
  expect(test.onAuthorityConflict).toHaveBeenCalledTimes(1);
  await waitFor(() =>
    expect(
      screen.getByRole("img", { name: "Pending release cover" }),
    ).toHaveAttribute("src", expect.stringContaining("staged-generation")),
  );
  expect(selectBodies).toEqual([{ expected_revision: 1 }]);
  expect(applyBodies).toHaveLength(1);

  fireEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(
    await screen.findByText(
      "Application started for 1 published tracks. Current covers will update only after publication validation.",
    ),
  ).toBeVisible();
  expect(selectBodies).toEqual([{ expected_revision: 1 }]);
  expect(applyBodies).toEqual([
    {
      expected_epoch: "epoch-1",
      expected_revision: 2,
      expected_pending_generation: "staged-generation",
    },
    {
      expected_epoch: "epoch-1",
      expected_revision: 2,
      expected_pending_generation: "staged-generation",
    },
  ]);
});

it("blocks Apply when another client replaces the staged pending cover", async () => {
  const selectBodies: unknown[] = [];
  const applyBodies: unknown[] = [];
  let coverReads = 0;
  let selectCount = 0;
  let applyCount = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () => {
      coverReads += 1;
      if (coverReads === 1) return HttpResponse.json(coverSummary());
      if (coverReads === 2)
        return HttpResponse.json(
          coverSummary({
            revision: 3,
            mode: "manual",
            pending_generation: "other-pending-generation",
            pending_mime: "image/jpeg",
            pending_sha256: "c".repeat(64),
          }),
        );
      return HttpResponse.json(
        coverSummary({
          revision: 6,
          mode: "manual",
          selected_generation: "replacement-generation",
          selected_mime: "image/jpeg",
          selected_sha256: "d".repeat(64),
        }),
      );
    }),
    candidateHandler(),
    http.post(
      "*/api/library/releases/:releaseId/cover/candidates/:imageId/select",
      async ({ request }) => {
        selectBodies.push(await request.json());
        selectCount += 1;
        if (selectCount === 1)
          return HttpResponse.json(
            coverSummary({
              revision: 2,
              mode: "manual",
              pending_generation: "candidate-generation",
              pending_mime: "image/jpeg",
              pending_sha256: "a".repeat(64),
            }),
          );
        return HttpResponse.json(
          coverSummary({
            revision: 5,
            mode: "manual",
            pending_generation: "replacement-generation",
            pending_mime: "image/jpeg",
            pending_sha256: "d".repeat(64),
          }),
        );
      },
    ),
    http.post(
      "*/api/library/releases/:releaseId/cover/apply",
      async ({ request }) => {
        applyBodies.push(await request.json());
        applyCount += 1;
        if (applyCount === 1)
          return HttpResponse.json(
            {
              detail:
                "library release cover or publication changed; refresh and retry",
            },
            { status: 409 },
          );
        return HttpResponse.json(batch(6, "replacement-generation"), {
          status: 202,
        });
      },
    ),
  );

  const test = renderEditor("epoch-1");
  await openEditor();
  const candidate = await screen.findByRole("button", {
    name: "Select artwork: Front, Front cover",
  });
  fireEvent.click(candidate);
  fireEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(
    await screen.findByText(
      "The cover changed since the artwork list loaded. The cover state was refreshed; select the artwork again.",
    ),
  ).toBeVisible();
  expect(test.onAuthorityConflict).toHaveBeenCalledTimes(1);
  expect(applyBodies).toEqual([
    {
      expected_epoch: "epoch-1",
      expected_revision: 2,
      expected_pending_generation: "candidate-generation",
    },
  ]);
  expect(
    screen.getByRole("img", { name: "Pending release cover" }),
  ).toHaveAttribute("src", expect.stringContaining("other-pending-generation"));
  await waitFor(() =>
    expect(screen.getByRole("button", { name: "Apply" })).toBeDisabled(),
  );

  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  fireEvent.click(
    screen.getByRole("button", {
      name: `Change release cover: ${releaseTitle}`,
    }),
  );
  await screen.findByRole("dialog", {
    name: `Release cover: ${releaseTitle}`,
  });
  expect(
    screen.getByText(
      "The cover changed since the artwork list loaded. The cover state was refreshed; select the artwork again.",
    ),
  ).toBeVisible();
  expect(screen.getByRole("button", { name: "Apply" })).toBeDisabled();

  fireEvent.click(
    await screen.findByRole("button", {
      name: "Select artwork: Front, Front cover",
    }),
  );
  expect(screen.getByRole("button", { name: "Apply" })).toBeEnabled();
  fireEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(
    await screen.findByText(
      "Application started for 1 published tracks. Current covers will update only after publication validation.",
    ),
  ).toBeVisible();
  expect(selectBodies).toEqual([
    { expected_revision: 1 },
    { expected_revision: 3 },
  ]);
  expect(applyBodies).toEqual([
    {
      expected_epoch: "epoch-1",
      expected_revision: 2,
      expected_pending_generation: "candidate-generation",
    },
    {
      expected_epoch: "epoch-1",
      expected_revision: 5,
      expected_pending_generation: "replacement-generation",
    },
  ]);
});

it("uses the refreshed publication epoch after an authority conflict", async () => {
  const applyBodies: unknown[] = [];
  let applyAttempts = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () =>
      HttpResponse.json(
        coverSummary({
          revision: 3,
          mode: "manual",
          selected_generation: "current-generation",
          pending_generation: "pending-generation",
          pending_mime: "image/jpeg",
          pending_sha256: "a".repeat(64),
        }),
      ),
    ),
    candidateHandler(),
    http.post(
      "*/api/library/releases/:releaseId/cover/apply",
      async ({ request }) => {
        applyBodies.push(await request.json());
        applyAttempts += 1;
        if (applyAttempts === 1)
          return HttpResponse.json(
            {
              detail:
                "library release cover or publication changed; refresh and retry",
            },
            { status: 409 },
          );
        return HttpResponse.json(batch(4, "pending-generation"), {
          status: 202,
        });
      },
    ),
  );
  const onAuthorityConflict = vi.fn();
  render(
    <EpochRefreshEditor
      onAuthorityConflict={onAuthorityConflict}
      onOperationsAdmitted={vi.fn()}
      onCoverSnapshot={vi.fn()}
    />,
  );
  await openEditor();
  await waitFor(() =>
    expect(screen.getByRole("button", { name: "Apply" })).toBeEnabled(),
  );
  fireEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(
    await screen.findByText(
      "library release cover or publication changed; refresh and retry",
    ),
  ).toBeVisible();
  expect(onAuthorityConflict).toHaveBeenCalledTimes(1);

  fireEvent.click(screen.getByRole("button", { name: "Apply" }));

  expect(
    await screen.findByText(
      "Application started for 1 published tracks. Current covers will update only after publication validation.",
    ),
  ).toBeVisible();
  expect(applyBodies).toEqual([
    {
      expected_epoch: "epoch-1",
      expected_revision: 3,
      expected_pending_generation: "pending-generation",
    },
    {
      expected_epoch: "epoch-2",
      expected_revision: 3,
      expected_pending_generation: "pending-generation",
    },
  ]);
});

it("does not continue a staged write after unmount", async () => {
  let releaseSelect = () => {};
  const selectGate = new Promise<void>((resolve) => {
    releaseSelect = resolve;
  });
  const selectBodies: unknown[] = [];
  const applyRequests = vi.fn();
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () =>
      HttpResponse.json(coverSummary()),
    ),
    candidateHandler(),
    http.post(
      "*/api/library/releases/:releaseId/cover/candidates/:imageId/select",
      async ({ request }) => {
        selectBodies.push(await request.json());
        await selectGate;
        return HttpResponse.json(
          coverSummary({
            revision: 2,
            mode: "manual",
            pending_generation: "candidate-generation",
            pending_mime: "image/jpeg",
            pending_sha256: "a".repeat(64),
          }),
        );
      },
    ),
    http.post("*/api/library/releases/:releaseId/cover/apply", () => {
      applyRequests();
      return HttpResponse.json(batch(3, "candidate-generation"), {
        status: 202,
      });
    }),
  );

  const test = renderEditor("epoch-1");
  await openEditor();
  fireEvent.click(
    await screen.findByRole("button", {
      name: "Select artwork: Front, Front cover",
    }),
  );
  fireEvent.click(screen.getByRole("button", { name: "Apply" }));
  await waitFor(() => expect(selectBodies).toHaveLength(1));

  test.unmount();
  releaseSelect();
  await new Promise((resolve) => setTimeout(resolve, 20));

  expect(applyRequests).not.toHaveBeenCalled();
  expect(test.onOperationsAdmitted).not.toHaveBeenCalled();
});

it("retries the selected cover without staging a draft", async () => {
  const retryBodies: unknown[] = [];
  const selectRequests = vi.fn();
  const applyRequests = vi.fn();
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () =>
      HttpResponse.json(
        coverSummary({
          revision: 4,
          mode: "manual",
          selected_generation: "current-generation",
          selected_mime: "image/png",
          selected_sha256: "f".repeat(64),
        }),
      ),
    ),
    candidateHandler(),
    http.post(
      "*/api/library/releases/:releaseId/cover/candidates/:imageId/select",
      () => {
        selectRequests();
        return HttpResponse.json(coverSummary());
      },
    ),
    http.post("*/api/library/releases/:releaseId/cover/apply", () => {
      applyRequests();
      return HttpResponse.json(batch(5, "current-generation"), {
        status: 202,
      });
    }),
    http.post(
      "*/api/library/releases/:releaseId/cover/retry",
      async ({ request }) => {
        retryBodies.push(await request.json());
        return HttpResponse.json(batch(5, "current-generation"), {
          status: 202,
        });
      },
    ),
  );

  renderEditor("epoch-1");
  await openEditor();
  fireEvent.click(
    screen.getByRole("button", { name: "Retry applying current cover" }),
  );

  expect(
    await screen.findByText(
      "Application started for 1 published tracks. Current covers will update only after publication validation.",
    ),
  ).toBeVisible();
  expect(retryBodies).toEqual([
    {
      expected_epoch: "epoch-1",
      expected_revision: 4,
      expected_selected_generation: "current-generation",
    },
  ]);
  expect(selectRequests).not.toHaveBeenCalled();
  expect(applyRequests).not.toHaveBeenCalled();
});

it("shows artwork still being prepared and retries the gallery", async () => {
  let candidateReads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () =>
      HttpResponse.json(coverSummary()),
    ),
    http.get("*/api/library/releases/:releaseId/cover/candidates", () => {
      candidateReads += 1;
      if (candidateReads === 1)
        return HttpResponse.json(
          { detail: "release artwork is still being downloaded" },
          { status: 503 },
        );
      return HttpResponse.json({
        items: [
          {
            id: "candidate-front",
            front: true,
            back: false,
            types: ["Front"],
            comment: "",
            thumbnail_url: candidateThumbnail,
          },
        ],
      });
    }),
  );

  renderEditor("epoch-1");
  await openEditor();

  expect(
    await screen.findByText(
      "Cover Art Archive artwork is still being prepared. Retry in a moment.",
    ),
  ).toBeVisible();
  fireEvent.click(
    screen.getByRole("button", { name: "Retry loading artwork" }),
  );

  expect(
    await screen.findByRole("button", {
      name: "Select artwork: Front",
    }),
  ).toBeVisible();
  expect(candidateReads).toBe(2);
});

const exhaustedImage = {
  image_id: "34",
  status: "exhausted",
  exhausted_epoch: "9007199254740993",
  saved_bytes: 4096,
  total_bytes: 8192,
  reason: "no_progress_limit",
};

function partialGallery(...items: unknown[]) {
  return HttpResponse.json({
    release_mbid: editionMBID,
    status: "partial",
    items,
  });
}

function deferred() {
  let resolve!: () => void;
  const promise = new Promise<void>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

it("loads gallery and picker independently and downloads only observed exhausted images", async () => {
  const reads: string[] = [];
  const bodies: unknown[] = [];
  const onSelect = vi.fn();
  const onApply = vi.fn();
  const galleryMayFinish = deferred();
  const retryMayFinish = deferred();
  const refreshMayFinish = deferred();
  let admitted = false;
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () =>
      HttpResponse.json(coverSummary()),
    ),
    candidateHandler(),
    http.get(galleryPath, async () => {
      reads.push("gallery");
      await galleryMayFinish.promise;
      if (admitted) await refreshMayFinish.promise;
      return HttpResponse.json({
        release_mbid: editionMBID,
        status: "partial",
        items: [
          admitted
            ? { image_id: "34", status: "pending", saved_bytes: 4096 }
            : {
                ...exhaustedImage,
                request_count: 7,
                max_requests: 30,
                last_failure: {
                  reason: "http_deadline",
                  stage: "processing_response",
                  http_status: 206,
                  duration_ms: 412,
                  duration_basis: "response_body",
                  raw_error: "secret://token@example.com/private",
                },
              },
          { image_id: "35", status: "pending", saved_bytes: 0 },
          { image_id: "36", status: "available", saved_bytes: 100 },
          { image_id: "37", status: "exhausted", saved_bytes: 0 },
        ],
      });
    }),
    http.post(retryGalleryPath, async ({ request }) => {
      bodies.push(await request.json());
      await retryMayFinish.promise;
      admitted = true;
      return HttpResponse.json({ accepted_count: 1 }, { status: 202 });
    }),
    http.post(
      "*/api/library/releases/:releaseId/cover/candidates/:imageId/select",
      onSelect,
    ),
    http.post("*/api/library/releases/:releaseId/cover/apply", onApply),
  );
  const host = renderEditor("epoch-1", editionMBID);
  await openEditor();
  const ready = await screen.findByRole("button", { name: /Select artwork/ });
  expect(reads).toEqual(["gallery"]);
  expect(ready).toBeEnabled();
  expect(
    screen.queryByRole("button", { name: "Download missing artwork" }),
  ).toBeNull();
  galleryMayFinish.resolve();

  const retry = await screen.findByRole("button", {
    name: "Download missing artwork",
  });
  expect(screen.queryByText("Front cover saved.")).toBeNull();
  expect(
    screen.getByText(/Download stopped making progress/),
  ).toHaveTextContent("Request budget used: 7 of 30");
  expect(screen.getByText("Last download failure")).toBeVisible();
  expect(screen.getByText("Processing response")).toBeVisible();
  expect(screen.getByText("206")).toBeVisible();
  expect(screen.getByText("Response body read duration:")).toBeVisible();
  expect(screen.getByText("412 ms")).toBeVisible();
  expect(screen.queryByText(/secret:\/\/token/)).toBeNull();
  retry.focus();
  fireEvent.click(retry);
  fireEvent.click(retry);
  expect(retry).toBeDisabled();
  expect(screen.getByText("Requesting missing artwork…")).toHaveFocus();
  expect(ready).toBeEnabled();
  fireEvent.click(ready);
  expect(ready).toHaveAttribute("aria-pressed", "true");
  retryMayFinish.resolve();

  expect(await screen.findByText("Artwork downloads queued: 1.")).toBeVisible();
  expect(retry).toBeDisabled();
  fireEvent.click(retry);
  refreshMayFinish.resolve();
  await waitFor(() => expect(retry).not.toBeInTheDocument());
  expect(ready).toHaveAttribute("aria-pressed", "true");
  expect(bodies).toEqual([
    {
      expected_release_mbid: editionMBID,
      targets: [{ image_id: "34", exhausted_epoch: "9007199254740993" }],
    },
  ]);
  expect(reads).toEqual(["gallery", "gallery"]);
  expect(onSelect).not.toHaveBeenCalled();
  expect(onApply).not.toHaveBeenCalled();
  expect(host.onOperationsAdmitted).not.toHaveBeenCalled();
});

it("keeps last known progress and polls after a failed gallery refresh", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
  let galleryReads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () =>
      HttpResponse.json(coverSummary()),
    ),
    candidateHandler(),
    http.get(galleryPath, () => {
      galleryReads += 1;
      if (galleryReads === 2) return new HttpResponse(null, { status: 503 });
      return partialGallery(exhaustedImage, {
        image_id: "35",
        status: "pending",
        saved_bytes: galleryReads === 1 ? 512 : 768,
      });
    }),
  );
  const host = renderEditor("epoch-1", editionMBID);
  try {
    await openEditor();
    expect(await screen.findByText(/512 bytes? saved/)).toBeVisible();
    expect(
      screen.getByRole("button", { name: "Download missing artwork" }),
    ).toBeEnabled();
    fireEvent.click(
      screen.getByRole("button", { name: "Check download status" }),
    );
    expect(
      await screen.findByText(
        "Couldn’t refresh artwork downloads. Showing the last known status.",
      ),
    ).toBeVisible();
    expect(screen.getByText(/512 bytes? saved/)).toBeVisible();
    expect(
      screen.getByRole("button", { name: /Select artwork/ }),
    ).toBeEnabled();
    expect(
      screen.getByRole("button", { name: "Check download status" }),
    ).toBeEnabled();
    expect(
      screen.queryByRole("button", { name: "Download missing artwork" }),
    ).toBeNull();

    await act(async () => vi.advanceTimersByTimeAsync(5000));
    expect(await screen.findByText(/768 bytes? saved/)).toBeVisible();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(
      screen.getByRole("button", { name: "Download missing artwork" }),
    ).toBeEnabled();
    expect(galleryReads).toBe(3);
  } finally {
    host.unmount();
    vi.useRealTimers();
  }
});

it("shows an all-exhausted gallery through 503, reports a failed retry, and refreshes on 204", async () => {
  let posts = 0;
  let galleryReads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () =>
      HttpResponse.json(coverSummary()),
    ),
    http.get(
      "*/api/library/releases/:releaseId/cover/candidates",
      () => new HttpResponse(null, { status: 503 }),
    ),
    http.get(galleryPath, () => {
      galleryReads += 1;
      return galleryReads === 1
        ? partialGallery(exhaustedImage)
        : HttpResponse.json({
            status: "empty",
            release_mbid: editionMBID,
            items: [],
          });
    }),
    http.post(retryGalleryPath, () => {
      posts += 1;
      return new HttpResponse(null, { status: posts === 1 ? 500 : 204 });
    }),
  );
  renderEditor("epoch-1", editionMBID);
  await openEditor();
  const retry = await screen.findByRole("button", {
    name: "Download missing artwork",
  });
  expect(
    screen.getByText("Some artwork is not ready to select."),
  ).toBeVisible();
  expect(
    screen.queryByText(
      "No Cover Art Archive artwork was found for this edition.",
    ),
  ).toBeNull();
  fireEvent.click(retry);
  expect(
    await screen.findByText("Couldn’t restart the downloads. Try again."),
  ).toBeVisible();
  fireEvent.click(retry);
  expect(
    await screen.findByText("No new downloads were queued."),
  ).toBeVisible();
  expect(
    await screen.findByText(
      "No Cover Art Archive artwork was found for this edition.",
    ),
  ).toBeVisible();
  expect(
    screen.queryByRole("button", { name: "Download missing artwork" }),
  ).toBeNull();
  expect(galleryReads).toBe(2);
});

it("does not restore old retry feedback after relinking and reopening", async () => {
  const retryMayFinish = deferred();
  const postStarted = deferred();
  let mbid = editionMBID;
  let galleryReads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId/cover", () =>
      HttpResponse.json(coverSummary()),
    ),
    candidateHandler(),
    http.get(galleryPath, () => {
      galleryReads += 1;
      return mbid === editionMBID
        ? partialGallery(exhaustedImage)
        : HttpResponse.json({ release_mbid: mbid, status: "empty", items: [] });
    }),
    http.post(retryGalleryPath, async () => {
      postStarted.resolve();
      await retryMayFinish.promise;
      return HttpResponse.json({ accepted_count: 1 }, { status: 202 });
    }),
  );
  const host = renderEditor("epoch-1", editionMBID);
  const dialog = await openEditor();
  fireEvent.click(
    await within(dialog).findByRole("button", {
      name: "Download missing artwork",
    }),
  );
  await postStarted.promise;
  mbid = relinkedMBID;
  host.relink(mbid);
  await within(dialog).findByText(
    "No Cover Art Archive artwork was found for this edition.",
  );
  fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(dialog).not.toBeInTheDocument());
  const reopened = await openEditor();
  await within(reopened).findByText(
    "No Cover Art Archive artwork was found for this edition.",
  );
  const lateRetry = nextResponse(
    `/api/library/releases/${releaseID}/cover/gallery/retry`,
    "POST",
  );
  await act(async () => {
    retryMayFinish.resolve();
    await lateRetry;
  });
  expect(galleryReads).toBe(3);
  expect(
    within(reopened).queryByText("Artwork downloads queued: 1."),
  ).toBeNull();
});
