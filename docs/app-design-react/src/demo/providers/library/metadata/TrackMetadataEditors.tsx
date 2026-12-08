import type { TrackMetadataEditorsModel } from "../../../../ui/features/library/metadata/TrackMetadataEditorsOutlet";
import { useMetadataEditorProvider } from "./useMetadataEditorProvider";
import {
  type TrackMetadataEditorsProps,
  useTrackMetadataEditorsDemoProvider,
} from "./useTrackMetadataEditorsDemoProvider";

export function useDemoTrackMetadataEditorsModel(
  props: TrackMetadataEditorsProps,
): TrackMetadataEditorsModel {
  const { recording, position, ...view } =
    useTrackMetadataEditorsDemoProvider(props);
  return {
    ...view,
    recording: {
      key: `${props.track.id}:recording`,
      useModel(editing) {
        return useMetadataEditorProvider(recording, editing);
      },
    },
    position: {
      key: `${props.track.id}:position`,
      useModel(editing) {
        return useMetadataEditorProvider(position, editing);
      },
    },
  };
}
