import {
  SourceArtifactCleanupView,
  type SourceArtifactCleanupViewProps,
} from "./SourceArtifactCleanupView";

export type SourceCleanupModel = SourceArtifactCleanupViewProps;

/** Keep the reader implementation fixed for a mount. */
export type SourceCleanupReader = { useModel: () => SourceCleanupModel };

/** Cleanup data, or a lazy reader that runs only on the loaded list page. */
export type SourceCleanupSource = SourceCleanupModel | SourceCleanupReader;

function ReadCleanup({ useModel }: SourceCleanupReader) {
  const model = useModel();
  return <SourceArtifactCleanupView {...model} />;
}

export function SourceCleanupOutlet({
  source,
}: {
  source: SourceCleanupSource;
}) {
  return "useModel" in source ? (
    <ReadCleanup useModel={source.useModel} />
  ) : (
    <SourceArtifactCleanupView {...source} />
  );
}
