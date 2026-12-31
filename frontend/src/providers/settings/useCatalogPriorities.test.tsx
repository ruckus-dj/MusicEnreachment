import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { expect, it, onTestFinished, vi } from "vitest";
import { getGetCatalogPoliciesQueryKey } from "../../api/generated/client";
import type {
  CatalogConfirmInputBody,
  CatalogPolicy,
  CatalogPriorityAlbum,
} from "../../api/generated/client.schemas";
import { server } from "../../test/server";
import { ProviderOrder } from "../../ui/features/settings/ProviderOrder";
import { useCatalogPriorities } from "./useCatalogPriorities";

const catalogs = "/api/settings/catalogs";
const calculate = "Preview library changes";
const apply = "Apply · 1";
const mb = { code: "musicbrainz", enabled: true } as const;
const local = { code: "local", enabled: true } as const;
const initial: CatalogPolicy[] = [
  { ...mb, priority: 1 },
  { ...local, priority: 2147483647 },
];
const albums: CatalogPriorityAlbum[] = [
  {
    release_id: "11111111-1111-4111-8111-111111111111",
    reason: "change",
    pinned_positions: 0,
    current: {
      code: "local",
      provider_release_id: "22222222-2222-4222-8222-222222222222",
      title: "Local edition",
    },
    proposed: {
      code: "musicbrainz",
      provider_release_id: "33333333-3333-4333-8333-333333333333",
      title: "New edition",
    },
    coverage: { covered: 2, total: 2 },
  },
  {
    release_id: "44444444-4444-4444-8444-444444444444",
    reason: "review",
    pinned_positions: 0,
  },
];

function Order() {
  const model = useCatalogPriorities(true, false);
  return <ProviderOrder locale="en" model={model} />;
}

function click(name: string) {
  fireEvent.click(screen.getByRole("button", { name }));
}

async function openPreview(...failures: (409 | 503 | "lost")[]) {
  let policies = initial;
  const requests: string[] = [];
  const updates: unknown[] = [];
  function nextSave(status: 204 | 409 | "lost", reloaded: CatalogPolicy[]) {
    server.use(
      http.put(catalogs, async ({ request }) => {
        requests.push("save");
        updates.push(await request.json());
        policies = reloaded;
        if (status === "lost") return HttpResponse.error();
        return new HttpResponse(null, { status });
      }),
    );
  }
  const commands: CatalogConfirmInputBody[] = [];
  const tokens: string[] = [];
  server.use(
    http.get(catalogs, () => {
      requests.push("policies");
      return HttpResponse.json(policies);
    }),
    http.get(`${catalogs}/preview`, () => {
      requests.push("preview");
      const token = (tokens.length + 1).toString(16).padStart(64, "0");
      tokens.push(token);
      return HttpResponse.json({ token, albums });
    }),
    http.post(`${catalogs}/confirm`, async ({ request }) => {
      requests.push("confirm");
      commands.push((await request.json()) as CatalogConfirmInputBody);
      const status = failures.shift();
      if (status === "lost") return HttpResponse.error();
      if (status) return HttpResponse.json({}, { status });
      return HttpResponse.json({ applied: 1 });
    }),
    http.all("/api/settings/media-providers", () => {
      requests.push("media-providers");
      return HttpResponse.json([]);
    }),
  );
  const client = new QueryClient();
  render(
    <QueryClientProvider client={client}>
      <Order />
    </QueryClientProvider>,
  );
  const button = await screen.findByRole("button", { name: calculate });
  expect(requests).toEqual(["policies"]);
  fireEvent.click(button);
  await screen.findByRole("button", { name: apply });
  expect(requests).toEqual(["policies", "preview"]);
  return { client, requests, commands, tokens, updates, nextSave };
}

it("shows review without a current edition and cancels without applying", async () => {
  const { requests } = await openPreview();
  expect(screen.getByText("Manual review required")).toBeVisible();
  expect(screen.getByText("No current edition")).toBeVisible();
  click("Cancel");
  expect(screen.getByRole("button", { name: calculate })).toBeEnabled();
  expect(screen.queryByText("Source will change")).toBeNull();
  expect(requests).toEqual(["policies", "preview"]);
});

it("blocks stale confirmation after a conflict until an explicit refresh", async () => {
  const { commands, tokens, requests } = await openPreview(409);
  click(apply);
  expect(await screen.findByRole("alert")).toHaveTextContent("Data changed");
  const refresh = await screen.findByRole("button", {
    name: "Refresh preview",
  });
  await waitFor(() => expect(refresh).toBeEnabled());
  expect(requests).toEqual(["policies", "preview", "confirm", "policies"]);
  expect(screen.getByRole("button", { name: apply })).toBeDisabled();
  expect(tokens).toHaveLength(1);
  fireEvent.click(refresh);
  await screen.findByText("Source will change");
  click(apply);
  await screen.findByText("Albums changed · 1");
  expect(commands.map(({ token }) => token)).toEqual(tokens);
  expect(tokens).toHaveLength(2);
});

it("replays the same command after busy and lost responses until success", async () => {
  vi.stubGlobal("crypto", {
    getRandomValues: crypto.getRandomValues.bind(crypto),
  });
  onTestFinished(() => {
    vi.unstubAllGlobals();
  });
  const { commands, tokens } = await openPreview(503, "lost");
  click(apply);
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "temporarily busy",
  );
  click(apply);
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "unclear whether the changes were applied",
  );
  click("Retry confirmation");
  await screen.findByText("Albums changed · 1");
  expect(tokens).toHaveLength(1);
  const first = commands[0];
  expect(first).toEqual({ token: tokens[0], request_id: expect.any(String) });
  expect(first.request_id).toMatch(
    /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
  );
  expect(commands).toEqual([first, first, first]);

  click(calculate);
  await screen.findByRole("button", { name: apply });
  expect(screen.queryByText("Albums changed · 1")).toBeNull();
  click(apply);
  await screen.findByText("Albums changed · 1");
  expect(tokens).toHaveLength(2);
  expect(commands).toHaveLength(4);
  expect(commands[3].token).toBe(tokens[1]);
  expect(commands[3].request_id).toBeTruthy();
  expect(commands[3].request_id).not.toBe(first.request_id);
});

it("reloads a toggle after a lost response and discards the preview and search cache", async () => {
  const { client, nextSave, requests, updates } = await openPreview();
  const key = getGetCatalogPoliciesQueryKey();
  client.setQueryData(key, { status: 200, data: initial });
  nextSave("lost", [initial[0], { ...initial[1], enabled: false }]);
  const name = "Local is enabled";
  fireEvent.click(screen.getByRole("switch", { name }));
  await screen.findByRole("switch", { name, checked: false });
  expect(screen.getByRole("alert")).toHaveTextContent("Save not confirmed");
  expect(client.getQueryData(key)).toBeUndefined();
  expect(updates).toEqual([
    { expected: initial, desired: [mb, { ...local, enabled: false }] },
  ]);
  expect(screen.queryByRole("button", { name: apply })).toBeNull();
  expect(requests).toEqual(["policies", "preview", "save", "policies"]);
});

function moveLocalFirst() {
  fireEvent.change(screen.getByRole("combobox", { name: "Position · Local" }), {
    target: { value: "0" },
  });
}

async function expectLocalFirst() {
  await waitFor(() =>
    expect(
      screen.getByRole("combobox", { name: "Position · Local" }),
    ).toHaveDisplayValue("1"),
  );
}

it("reorders opposite priority bounds in one atomic PUT", async () => {
  const { nextSave, requests, updates } = await openPreview();
  nextSave(204, [
    { ...local, priority: 1 },
    { ...mb, priority: 2147483647 },
  ]);
  moveLocalFirst();
  await expectLocalFirst();
  expect(updates).toEqual([{ expected: initial, desired: [local, mb] }]);
  expect(requests).toEqual(["policies", "preview", "save", "policies"]);
});

it("reloads conflicting policies and waits for a new move with fresh expected values", async () => {
  const { nextSave, requests, updates } = await openPreview();
  const disabled = { ...mb, enabled: false };
  const fresh = [
    { ...disabled, priority: 10 },
    { ...local, priority: 20 },
  ];
  nextSave(409, fresh);
  moveLocalFirst();
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Catalog settings changed",
  );
  await screen.findByRole("switch", {
    name: "MusicBrainz is enabled",
    checked: false,
  });
  expect(screen.queryByRole("button", { name: apply })).toBeNull();
  expect(requests).toEqual(["policies", "preview", "save", "policies"]);
  expect(updates).toEqual([{ expected: initial, desired: [local, mb] }]);

  nextSave(204, [
    { ...local, priority: 10 },
    { ...disabled, priority: 20 },
  ]);
  moveLocalFirst();
  await expectLocalFirst();
  expect(updates[1]).toEqual({ expected: fresh, desired: [local, disabled] });
  expect(screen.queryByRole("alert")).toBeNull();
  expect(requests).toEqual([
    "policies",
    "preview",
    "save",
    "policies",
    "save",
    "policies",
  ]);
});
