import "@testing-library/jest-dom/vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { useState } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type {
  ReleaseCoverPositionOperation,
  ReleaseCoverSummary,
} from "../../api/generated/client.schemas";
import { I18nProvider } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { server } from "../../test/server";
import {
  ReleaseCoverEditorDialog,
  ReleaseCoverEditorOutlet,
  ReleaseCoverEditorTrigger,
} from "../../ui/features/library/ReleaseCoverEditorOutlet";
import { ReleaseCoverEditor } from "./newReleaseCoverEditor";

const releaseID = "release-1";
const releaseTitle = "Test release";
const candidateThumbnail =
  "/api/library/releases/release-1/cover/candidates/front.jpg";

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

function renderEditor(epoch?: string) {
  const onOperationsAdmitted = vi.fn();
  const onAuthorityConflict = vi.fn();
  const onCoverSnapshot = vi.fn();
  const view = render(
    <I18nProvider>
      <ReleaseCoverEditorOutlet
        source={{
          bind: (children) => (
            <ReleaseCoverEditor
              releaseId={releaseID}
              epoch={epoch}
              onOperationsAdmitted={onOperationsAdmitted}
              onAuthorityConflict={onAuthorityConflict}
              onCoverSnapshot={onCoverSnapshot}
            >
              {children}
            </ReleaseCoverEditor>
          ),
        }}
      >
        <ReleaseCoverEditorTrigger
          locale="en"
          title={releaseTitle}
          artwork={{ imageAlt: "Test release cover" }}
        />
        <ReleaseCoverEditorDialog locale="en" releaseTitle={releaseTitle} />
      </ReleaseCoverEditorOutlet>
    </I18nProvider>,
  );
  return {
    ...view,
    onOperationsAdmitted,
    onAuthorityConflict,
    onCoverSnapshot,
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
          bind: (children) => (
            <ReleaseCoverEditor
              releaseId={releaseID}
              epoch={epoch}
              onOperationsAdmitted={onOperationsAdmitted}
              onAuthorityConflict={() => {
                onAuthorityConflict();
                setEpoch("epoch-2");
              }}
              onCoverSnapshot={onCoverSnapshot}
            >
              {children}
            </ReleaseCoverEditor>
          ),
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
