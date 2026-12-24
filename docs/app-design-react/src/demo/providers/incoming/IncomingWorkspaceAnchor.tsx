import { useLayoutEffect, useRef } from "react";
import { useHashLocation } from "../../../ui/app/hashLocation";
import type { IncomingCreationData } from "../../../ui/features/incoming/IncomingCreationOutlet";
import type { IncomingMatchingSource } from "../../../ui/features/incoming/IncomingMatchingOutlet";
import type { IncomingWorkspaceData } from "../../../ui/features/incoming/IncomingWorkspaceView";
import {
  type IncomingMatchingRoute,
  parseIncomingGroupsRoute,
} from "../../../ui/features/incoming/incomingGroupsRoute";
import { useDemoMatchingReview } from "../matching/useDemoMatchingReview";
import {
  type IncomingScreenProps,
  useIncomingScreenDemoProvider,
} from "./IncomingScreen";

type DemoIncomingInputs = {
  matchingPolicy?: { catalogs: readonly string[]; threshold: number };
  musicBrainzBaseURL?: string;
  list: IncomingScreenProps;
  creationData?: IncomingCreationData | null;
};

export function useDemoIncomingWorkspaceData({
  list,
  matchingPolicy,
  musicBrainzBaseURL,
  creationData,
}: DemoIncomingInputs): IncomingWorkspaceData & {
  matching?: IncomingMatchingSource;
} {
  const route = parseIncomingGroupsRoute(useHashLocation());
  const current = route?.view === "matching" ? route : undefined;
  const last = useRef<IncomingMatchingRoute>(undefined);
  useLayoutEffect(() => {
    if (current) last.current = current;
  }, [current]);
  const matching = current ?? last.current;
  const listModel = useIncomingScreenDemoProvider(list);
  return {
    creationData,
    list: listModel,
    matching: matching
      ? {
          useModel: useDemoMatchingReview.bind(null, {
            ...list,
            matchingPolicy,
            musicBrainzBaseURL,
            route: matching,
            hidden: !current || Boolean(current.creatingLocalRelease),
            rows: listModel.groups?.rows ?? [],
          }),
        }
      : undefined,
  };
}
