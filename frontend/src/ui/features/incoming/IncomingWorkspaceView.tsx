import { useLayoutEffect, useRef } from "react";
import { useHashLocation } from "../../app/hashLocation";
import type { ReadMatchingWorkspace } from "../matching/matchingWorkspaceData";
import {
  type IncomingCreationData,
  IncomingCreationOutlet,
  IncomingCreationRouteOutlet,
  type IncomingCreationSource,
} from "./IncomingCreationOutlet";
import type { IncomingListModel } from "./IncomingListModel";
import { IncomingListOutlet } from "./IncomingListOutlet";
import {
  IncomingMatchingOutlet,
  IncomingMatchingRouteOutlet,
  type IncomingMatchingSource,
  type IncomingReviewReader,
  IncomingReviewRouteOutlet,
} from "./IncomingMatchingOutlet";
import {
  type IncomingGroupsRoute,
  type IncomingMatchingRoute,
  readIncomingListLocation,
} from "./incomingGroupsRoute";
import { incomingScreenClass } from "./incomingStyles";

export interface IncomingWorkspaceData {
  creationData?: IncomingCreationData | null;
  useMatchingData?: ReadMatchingWorkspace;
  useReviewModel?: IncomingReviewReader;
  list?: IncomingListModel | null;
  usePublicationData?: (enabled: boolean) => IncomingListModel["publication"];
}

interface IncomingWorkspaceViewProps extends IncomingWorkspaceData {
  route?: IncomingGroupsRoute;
  creation?: IncomingCreationSource | null;
  matching?: IncomingMatchingSource | null;
}

function IncomingPublicationList({
  list,
  usePublicationData,
}: {
  list: IncomingListModel;
  usePublicationData: NonNullable<IncomingWorkspaceData["usePublicationData"]>;
}) {
  const location = readIncomingListLocation(useHashLocation());
  const publication = usePublicationData(
    !list.hidden && location.isList && location.section === "publication",
  );
  return <IncomingListOutlet model={{ ...list, publication }} />;
}

export function IncomingWorkspaceView({
  route,
  creation,
  creationData,
  list,
  matching,
  useMatchingData,
  useReviewModel,
  usePublicationData,
}: IncomingWorkspaceViewProps) {
  const lastMatching = useRef<IncomingMatchingRoute>(undefined);
  const currentMatching = route?.view === "matching" ? route : undefined;
  useLayoutEffect(() => {
    if (currentMatching) lastMatching.current = currentMatching;
  }, [currentMatching]);
  // Keep the matching controller alive with the last exact selection, never
  // with stale data or callbacks from the provider that supplied that route.
  const matchingRoute = currentMatching ?? lastMatching.current;
  const creatingLocalRelease = currentMatching?.creatingLocalRelease === true;
  const visible = Boolean(currentMatching && !creatingLocalRelease);
  const listModel =
    list &&
    (route || useMatchingData || useReviewModel
      ? { ...list, hidden: route?.view !== "list" }
      : list);
  return (
    <section className={incomingScreenClass}>
      {creationData && creatingLocalRelease ? (
        <IncomingCreationRouteOutlet
          key={currentMatching.groupId}
          route={currentMatching}
          data={creationData}
        />
      ) : creation ? (
        <IncomingCreationOutlet source={creation} />
      ) : null}
      {listModel ? (
        usePublicationData ? (
          <IncomingPublicationList
            list={listModel}
            usePublicationData={usePublicationData}
          />
        ) : (
          <IncomingListOutlet model={listModel} />
        )
      ) : null}
      {useMatchingData && matchingRoute ? (
        <IncomingMatchingRouteOutlet
          route={matchingRoute}
          hidden={!visible}
          useMatchingData={useMatchingData}
        />
      ) : useReviewModel && matchingRoute ? (
        <IncomingReviewRouteOutlet
          route={matchingRoute}
          visible={visible}
          readEvaluation={Boolean(currentMatching)}
          useReviewModel={useReviewModel}
        />
      ) : (
        <IncomingMatchingOutlet source={matching} />
      )}
    </section>
  );
}
