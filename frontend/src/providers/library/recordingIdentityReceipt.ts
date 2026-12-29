import type { QueryClient } from "@tanstack/react-query";
import { createUUID } from "../../api/client/uuid";
import {
  confirmRecordingIdentity,
  getGetLibraryRecordingMetadataQueryKey,
  getGetLibraryReleaseQueryKey,
  getRecordingIdentityReceipt,
} from "../../api/generated/client";
import type { RecordingIdentityReceipt } from "../../api/generated/client.schemas";
import type {
  IdentityReceipt,
  ReceiptState,
} from "../../ui/features/library/CommandReceipt";
import type {
  IdentityIntent,
  IdentityPreview,
} from "../../ui/features/library/RecordingIdentity";
import { identityId, sameIntent } from "./recordingIdentityPreview";

type Request = {
  expected: IdentityReceipt;
  releases: string[];
};
type Outcome = {
  request: Request;
  receipt: ReceiptState;
  busy: boolean;
};

const pending = new Map<string, Outcome>();
const listeners = new Set<(outcome: Outcome) => void>();

export function subscribeIdentity(listener: (outcome: Outcome) => void) {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

function storageKey(recordingId: string) {
  return `recording-identity:${recordingId}`;
}

function matches(value: RecordingIdentityReceipt, expected: IdentityReceipt) {
  return (
    value &&
    sameIntent(value, expected) &&
    value.request_id === expected.request_id &&
    value.affected_positions === expected.affected_positions &&
    value.affected_releases === expected.affected_releases
  );
}

function restore(recordingId: string): Request | undefined {
  try {
    const raw = sessionStorage.getItem(storageKey(recordingId));
    if (!raw) return;
    const { expected, releases }: Request = JSON.parse(raw);
    if (
      expected.recording_id === recordingId &&
      identityId(recordingId) &&
      identityId(expected.release_id) &&
      identityId(expected.request_id) &&
      identityId(expected.current_id) &&
      identityId(expected.target_id) &&
      expected.current_id !== expected.target_id &&
      (expected.provider === "local" || expected.provider === "musicbrainz") &&
      Array.isArray(releases) &&
      releases.every(identityId) &&
      releases.includes(expected.release_id) &&
      new Set(releases).size === releases.length &&
      releases.length === expected.affected_releases &&
      Number.isSafeInteger(expected.affected_positions) &&
      expected.affected_positions >= releases.length
    )
      return { expected, releases };
  } catch {
    // In-memory requests survive remounts even without session storage.
  }
}

function active(request: Request) {
  return pending.get(request.expected.recording_id)?.request === request;
}

function publish(outcome: Outcome) {
  const { request, receipt } = outcome;
  const id = request.expected.recording_id;
  if (receipt.status === "unknown") pending.set(id, outcome);
  else {
    if (!active(request)) return;
    pending.delete(id);
    try {
      sessionStorage.removeItem(storageKey(id));
    } catch {
      // The server receipt remains authoritative.
    }
  }
  for (const listener of listeners) listener(outcome);
}

function unknown(
  client: QueryClient,
  request: Request,
  busy: boolean,
  notFound = false,
) {
  const { request_id, release_id } = request.expected;
  publish({
    request,
    busy,
    receipt: {
      status: "unknown",
      id: request_id,
      release_id,
      notFound,
      read(id) {
        if (
          id === request_id &&
          active(request) &&
          !pending.get(request.expected.recording_id)?.busy
        )
          void read(client, request);
      },
    },
  });
}

function saved(client: QueryClient, request: Request) {
  if (!active(request)) return;
  const identity = request.expected;
  const paths = new Set(
    request.releases.map((id) => getGetLibraryReleaseQueryKey(id)[0]),
  );
  const recordingKey = getGetLibraryRecordingMetadataQueryKey(
    identity.recording_id,
  )[0];
  void client.invalidateQueries({
    predicate: ({ queryKey: [key, id] }) => {
      if (key === recordingKey) return true;
      if (key === "album-review")
        return typeof id === "string" && request.releases.includes(id);
      if (typeof key !== "string") return false;
      // Orval stores the entire path, including the position suffix, in key[0].
      for (const path of paths)
        if (key === path || key.startsWith(`${path}/`)) return true;
      return false;
    },
  });
  publish({
    request,
    busy: false,
    receipt: {
      status: "saved",
      identity,
      request_id: identity.request_id,
      release_id: identity.release_id,
      summary: { en: "Recording link updated", ru: "Связь записи изменена" },
    },
  });
}

const reading = new Set<Request>();

async function read(client: QueryClient, request: Request) {
  if (!active(request) || reading.has(request)) return;
  reading.add(request);
  unknown(client, request, true);
  const expected = request.expected;
  let notFound = false;
  try {
    const response = await getRecordingIdentityReceipt(
      expected.release_id,
      expected.request_id,
      { cache: "no-store" },
    );
    if (response.status === 200 && matches(response.data, expected))
      return saved(client, request);
    notFound = response.status === 404;
  } catch {
    // A GET may race the commit or fail independently of it.
  } finally {
    reading.delete(request);
  }
  if (active(request)) unknown(client, request, false, notFound);
}

export function recoverIdentity(client: QueryClient, recordingId: string) {
  const request = pending.get(recordingId)?.request ?? restore(recordingId);
  if (!request) return;
  unknown(client, request, true);
  void read(client, request);
}

export async function saveIdentity(
  client: QueryClient,
  intent: IdentityIntent,
  preview: IdentityPreview,
  accepted: boolean,
) {
  if (
    pending.has(intent.recording_id) ||
    !preview.complete ||
    !preview.token ||
    preview.blockers.length ||
    !sameIntent(preview, intent) ||
    (preview.needs_approval && !accepted)
  )
    return;
  const expected = {
    ...intent,
    request_id: createUUID(),
    affected_positions: preview.affected_positions,
    affected_releases: preview.affected_releases,
  };
  const request = {
    expected,
    releases: [...new Set(preview.positions.map((row) => row.release_id))],
  };
  try {
    sessionStorage.setItem(
      storageKey(intent.recording_id),
      JSON.stringify(request),
    );
  } catch {
    // Keep the in-flight request in memory.
  }
  unknown(client, request, true);
  const { release_id, ...draft } = intent;
  try {
    // Navigation must not cancel an already submitted write.
    const response = await confirmRecordingIdentity(release_id, {
      ...draft,
      token: preview.token,
      request_id: expected.request_id,
      accept_manual: preview.needs_approval && accepted,
    });
    if (response.status === 200 && matches(response.data, expected))
      return saved(client, request);
    if (
      response.status === 503 &&
      response.data?.detail === "recording_identity_confirm_busy"
    )
      return publish({
        request,
        busy: false,
        receipt: { status: "rejected", reason: "busy" },
      });
    if (
      [400, 404, 409, 422].includes(response.status) ||
      (response.status === 503 &&
        response.data?.detail === "recording_identity_unavailable")
    )
      return publish({ request, busy: false, receipt: { status: "rejected" } });
  } catch {
    // Resolve uncertain writes only by their original request, never by replay.
  }
  await read(client, request);
}
