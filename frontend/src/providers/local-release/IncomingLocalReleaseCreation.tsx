import { useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import {
  createIncomingGroupLocalRelease,
  getGetIncomingGroupMatchingQueryKey,
  getGetIncomingGroupsQueryKey,
} from "../../api/generated/client";
import { useI18n } from "../../app/i18n/host";
import type { IncomingCreationEditorData } from "../../ui/features/incoming/IncomingCreationOutlet";
import type { LocalReleaseGenreCatalogModel } from "../../ui/features/local-release/LocalReleaseGenreCatalogOutlet";
import type {
  createGroupReleaseOwner,
  prepareGroupRelease,
} from "./createGroupRelease";
import { checkLocalReleaseEditions } from "./localReleaseLookups";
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
  const [localEditions, setLocalEditions] = useState(new Set<string>());

  return {
    editor: {
      incomingLabel: label,
      suggestedArtist: suggested.artist,
      suggestedTitle: suggested.title,
      groupDraft: session.initial,
      retryGroup: session.retry,
      artists: [],
      recordings: [],
      checkRelease: async (artist, title, signal) => {
        const editions = await checkLocalReleaseEditions(
          groupId,
          current?.groupRevision ?? groupRevision,
          artist,
          title,
          signal,
        );
        signal?.throwIfAborted();
        setLocalEditions(
          new Set(
            editions
              .filter((hit) => hit.provider === "Local")
              .map((hit) => hit.id),
          ),
        );
        return editions;
      },
      findRecordings: catalogUnavailable,
      findArtists: catalogUnavailable,
      saveArtist: catalogUnavailable,
      saveRecording: catalogUnavailable,
      useGenreCatalog: useLiveLocalReleaseGenreCatalog,
    },
    useRelease: (id) => ({
      kind: localEditions.has(id) ? "local" : "prepare",
      id,
    }),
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
