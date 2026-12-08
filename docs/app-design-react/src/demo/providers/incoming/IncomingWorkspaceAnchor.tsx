import type { IncomingCreationData } from "../../../ui/features/incoming/IncomingCreationOutlet";
import type { IncomingWorkspaceData } from "../../../ui/features/incoming/IncomingWorkspaceView";
import { useDemoMatchingData } from "../matching/useDemoMatchingData";
import {
  type IncomingScreenProps,
  useIncomingScreenDemoProvider,
} from "./IncomingScreen";

type DemoIncomingInputs = {
  list: IncomingScreenProps;
  creationData?: IncomingCreationData | null;
};

export function useDemoIncomingWorkspaceData({
  list,
  creationData,
}: DemoIncomingInputs): IncomingWorkspaceData {
  return {
    creationData,
    list: useIncomingScreenDemoProvider(list),
    useMatchingData: function useMatchingData(request) {
      return useDemoMatchingData({ ...list, ...request });
    },
  };
}
