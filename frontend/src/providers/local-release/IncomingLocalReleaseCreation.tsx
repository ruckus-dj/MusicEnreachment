import { useQueryClient } from "@tanstack/react-query";
import { useLayoutEffect, useRef, useState } from "react";
import {
  createIncomingGroupLocalRelease,
  getGetIncomingGroupMatchingQueryKey,
  getGetIncomingGroupsQueryKey,
} from "../../api/generated/client";
import { useI18n } from "../../app/i18n/host";
import type { IncomingCreationEditorData } from "../../ui/features/incoming/IncomingCreationOutlet";
import type { LocalReleaseGenreCatalogModel } from "../../ui/features/local-release/LocalReleaseGenreCatalogOutlet";
import { localSearch, musicBrainzSearch } from "../editionSearch";
import { useManualCatalogs } from "../incoming/manualCatalogs";
import type {
  createGroupReleaseOwner,
  prepareGroupRelease,
} from "./createGroupRelease";
import {
  checkLocalReleaseEditions,
  type EditionCheck,
  loadMoreEditions,
} from "./localReleaseLookups";
import { useProviderGenreCatalog } from "./ProviderCatalogGenreField";

function useLiveLocalReleaseGenreCatalog(): LocalReleaseGenreCatalogModel {
  const { locale } = useI18n();
  const catalog = useProviderGenreCatalog(locale);
  return { catalog };
}

type Owner = ReturnType<typeof createGroupReleaseOwner>;
type Prepared = ReturnType<typeof prepareGroupRelease>;

function catalogUnavailable(): never {
  throw new Error("Group tracks come from incoming files");
}

export function useIncomingCreationEditorData({
  owner,
  current,
  stale,
  recovery,
  label,
}: {
  owner: Owner;
  current?: Prepared;
  stale: boolean;
  recovery: ReturnType<Owner["recover"]>;
  label: string;
}): IncomingCreationEditorData {
  const queryClient = useQueryClient();
  const [session] = useState(() => {
    const prepared = recovery?.prepared ?? current;
    if (!prepared) throw new Error("Missing incoming group");
    const draft = recovery?.draft;
    return {
      prepared,
      save: owner.command(prepared),
      retry: Boolean(draft),
      initial: draft
        ? {
            ...draft,
            artist: draft.groupArtist,
            title: draft.release_group_title,
            edition:
              draft.title === draft.release_group_title ? "" : draft.title,
            editionDetails: draft.edition,
          }
        : prepared.initial,
    };
  });
  const { groupId, groupRevision, suggested } = session.prepared;
  const policies = useManualCatalogs();
  const revision = current?.groupRevision ?? groupRevision;
  const group = JSON.stringify([current?.groupId ?? groupId, revision]);
  const active = useRef<{ group: string; policy?: string } | null>(null);
  useLayoutEffect(() => {
    const request = active.current;
    if (
      request &&
      (request.group !== group ||
        (request.policy !== undefined && request.policy !== policies.key))
    )
      active.current = null;
  }, [group, policies.key]);
  const [checked, setChecked] = useState<{
    group: string;
    policy: string;
    artist: string;
    title: string;
    result: EditionCheck;
  }>();
  const valid =
    checked && checked.group === group && checked.policy === policies.key;
  if (checked && !valid) setChecked(undefined);
  const check = valid ? checked.result : undefined;

  return {
    editor: {
      incomingLabel: label,
      suggestedArtist: suggested.artist,
      suggestedTitle: suggested.title,
      groupDraft: session.initial,
      retryGroup: session.retry,
      artists: [],
      recordings: [],
      failedCatalogs: check?.failedCatalogs,
      checkedHits: check?.hits,
      moreEditions: (["localNext", "next"] as const).flatMap((slot) => {
        const cursor = check?.[slot];
        if (!check || !cursor) return [];
        const catalog = slot === "localNext" ? localSearch : musicBrainzSearch;
        return [
          {
            key: JSON.stringify([check.key, catalog.code, cursor.offset]),
            provider: catalog.name,
            load: async (signal: AbortSignal) => {
              const result = await loadMoreEditions(check, signal, slot);
              signal.throwIfAborted();
              const items = result.pages.get(catalog.code);
              if (!items || result.key !== check.key)
                throw new Error("Missing edition page");
              setChecked((latest) => {
                if (!latest || latest.result[slot] !== cursor) return latest;
                // The other catalog may have advanced during this request.
                const pages = new Map(latest.result.pages);
                pages.set(catalog.code, items);
                return {
                  ...latest,
                  result: {
                    ...latest.result,
                    pages,
                    hits: [...pages.values()].flat(),
                    [slot]: result[slot],
                  },
                };
              });
              return items;
            },
          },
        ];
      }),
      checkInvalid: !valid,
      onResetCheck: () => {
        active.current = null;
        setChecked(undefined);
      },
      // A pending command only permits replay of its exact original draft.
      needsEditionCheck: (draft) =>
        !owner.recover(groupId) &&
        (!checked ||
          !valid ||
          checked.result.failedCatalogs.length > 0 ||
          checked.artist !== draft.groupArtist ||
          checked.title !== draft.release_group_title),
      checkRelease: async (artist, title, signal) => {
        const request: { group: string; policy?: string } = { group };
        active.current = request;
        const policy = await policies.refresh();
        signal?.throwIfAborted();
        if (request !== active.current) throw new Error("Group changed");
        request.policy = policy.key;
        const result = await checkLocalReleaseEditions(
          groupId,
          revision,
          artist,
          title,
          policy,
          signal,
          check,
        );
        signal?.throwIfAborted();
        if (request !== active.current) throw new Error("Stale edition check");
        setChecked({ group, policy: policy.key, artist, title, result });
        return result.hits;
      },
      findRecordings: catalogUnavailable,
      findArtists: catalogUnavailable,
      saveArtist: catalogUnavailable,
      saveRecording: catalogUnavailable,
      useGenreCatalog: useLiveLocalReleaseGenreCatalog,
    },
    useRelease: (id) => check?.hits.find((hit) => hit.id === id)?.selection,
    saveRelease: (draft) =>
      session.save(draft, stale ? undefined : current, async (body) => {
        const result = await createIncomingGroupLocalRelease(groupId, body);
        if (result.status === 422) return { kind: "rejected" };
        if (result.status !== 200 && result.status !== 409)
          throw new Error("Unknown Local release outcome");

        // The group count shares the list key prefix.
        void queryClient.invalidateQueries({
          queryKey: getGetIncomingGroupsQueryKey(),
        });
        void queryClient.invalidateQueries({
          queryKey: getGetIncomingGroupMatchingQueryKey(groupId),
        });
        if (result.status === 409) return { kind: "conflict" };
        return { kind: "accepted", releaseId: result.data.provider_release_id };
      }),
  };
}
