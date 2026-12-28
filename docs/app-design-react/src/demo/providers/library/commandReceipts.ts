import { useRef, useState } from "react";
import type {
  IdentityReceipt,
  ReceiptState,
} from "../../../ui/features/library/CommandReceipt";
import { identityId } from "./recordingIdentity";
import type { SourceMap } from "./sourceMaps";

export function metadataKey(map: SourceMap | undefined, id: string) {
  const pair = map?.positions[id];
  if (!map?.provider.trim() || !map.edition.trim() || !pair?.trim())
    return null;
  const provider = map.provider.toLowerCase();
  return {
    provider,
    provider_release_id: identityId(provider + "/edition", map.edition),
    provider_track_id: identityId(provider + "/track", pair),
  };
}

export type IdentityConfirmation = Omit<
  IdentityReceipt,
  "release_id" | "affected_positions" | "affected_releases"
> & {
  path: { release_id: string };
  token: string;
  accept_manual: boolean;
};

type Result = Extract<ReceiptState, { status: "saved" }>;
export const planToken = () =>
  Array.from(crypto.getRandomValues(new Uint8Array(32)), (byte) =>
    byte.toString(16).padStart(2, "0"),
  ).join("");
type SourceConfirmation = {
  path: { release_id: string };
  request_id: string;
  token: string;
  scope: "album" | "position";
  action: "pin" | "unpin";
  provider_release_id?: string;
  position_id?: string;
  allow_full_projection: boolean;
};
type Operation =
  | "metadata_source"
  | "catalog_match"
  | "recording_identity"
  | "catalog_refresh";
export type CatalogRefresh = {
  path: { release_id: string };
  request_id: string;
  lookup_operation_id: string;
  refresh_token: string;
};
export type CatalogIntent = {
  path: { release_id: string };
  provider: string;
  edition_id: string;
  pairs: readonly {
    position_id: string;
    provider_track_id: string;
    explicit: boolean;
  }[];
};
export type CatalogConfirmation = CatalogIntent & {
  token: string;
  request_id: string;
  accept_manual: boolean;
};

// Lose the first accepted reply for each album and operation in this session.
// Reading the receipt never calls the mutation again.
export function useCommandReceipts(operation: Operation) {
  const records = useRef(new Map<string, Result>());
  const requests = useRef(new Map<string, string>());
  const pending = useRef(new Map<string, string>());
  const interrupted = useRef(new Set<string>());
  const [results, setResults] = useState<Record<string, ReceiptState>>({});
  function forAlbum(album: string) {
    function show(value: ReceiptState, owners = [album]) {
      setResults((previous) => {
        const next = { ...previous };
        for (const id of owners) next[id] = value;
        return next;
      });
    }
    return {
      receipt: results[album],
      confirm(
        save: () => boolean,
        summary:
          | string
          | { summary: Result["summary"]; identity: IdentityReceipt }
          | { summary: string; changed: number; new_manual: number },
        queued?: number,
        affected: string[] = [],
        command?:
          | CatalogConfirmation
          | CatalogRefresh
          | IdentityConfirmation
          | SourceConfirmation,
      ) {
        const owners = [...new Set([album, ...affected])];
        if (owners.some((id) => pending.current.has(id))) return false;
        if (!command) return false;
        const key = command.request_id;
        {
          if (
            command.path.release_id !== identityId("release", album) ||
            (operation === "metadata_source" &&
              (!("scope" in command) ||
                (command.scope === "position") !== !!command.position_id ||
                (command.action === "pin") !== !!command.provider_release_id ||
                queued === undefined ||
                !Number.isSafeInteger(queued) ||
                queued < 0)) ||
            !key ||
            (operation === "catalog_match" && !("pairs" in command)) ||
            (operation === "recording_identity" &&
              !("recording_id" in command)) ||
            (operation !== "catalog_refresh"
              ? !("token" in command && /^[0-9a-f]{64}$/.test(command.token))
              : !(
                  "refresh_token" in command &&
                  /^[0-9a-f]{64}$/.test(command.refresh_token) &&
                  command.lookup_operation_id
                ))
          )
            return false;
          const binding = JSON.stringify(command);
          const previous = requests.current.get(key);
          if (previous !== undefined) {
            const result = records.current.get(key);
            if (previous !== binding || !result) return false;
            show(result, owners);
            return true;
          }
          requests.current.set(key, binding);
        }
        if (!save()) {
          show({ status: "rejected" });
          return false;
        }
        const result: Result = {
          status: "saved",
          ...(typeof summary === "string" ? { summary } : summary),
        };
        if (operation === "metadata_source") result.queued = queued;
        if (
          (operation === "metadata_source" || operation === "catalog_match") &&
          "token" in command
        ) {
          result.token = command.token;
          result.release_id = command.path.release_id;
          result.request_id = key;
        }
        records.current.set(key, result);
        if (interrupted.current.has(album)) show(result, owners);
        else {
          interrupted.current.add(album);
          for (const owner of owners) pending.current.set(owner, key);
          // A first read may race transaction visibility (HTTP 404).
          let visible =
            operation !== "catalog_match" && operation !== "recording_identity";
          const unknown: Extract<ReceiptState, { status: "unknown" }> = {
            status: "unknown",
            id: key,
            release_id: command.path.release_id,
            read(id) {
              if (id !== key || pending.current.get(album) !== id) return;
              if (!visible) {
                visible = true;
                show({ ...unknown, notFound: true }, owners);
                return;
              }
              const accepted = records.current.get(id);
              if (!accepted) return;
              if (
                "token" in command &&
                operation !== "recording_identity" &&
                (accepted.token !== command.token ||
                  accepted.release_id !== command.path.release_id ||
                  accepted.request_id !== id)
              )
                return;
              if (
                operation === "recording_identity" &&
                (accepted.identity?.release_id !== album ||
                  accepted.identity.request_id !== id)
              )
                return;
              for (const owner of owners) pending.current.delete(owner);
              show(accepted, owners);
            },
          };
          show(unknown, owners);
        }
        return true;
      },
    };
  }
  forAlbum.results = results;
  return forAlbum;
}
