import { readMatchingSourcePath } from "./matchingSourcePath";
import type { MatchingWorkspaceSource } from "./types";

export function MatchingSourcePathLabel({
  source,
}: {
  source: MatchingWorkspaceSource;
}) {
  const pathParts = readMatchingSourcePath(source.path);
  return (
    <span className="flex min-w-0 items-baseline text-xs leading-4">
      {pathParts?.parents.length ? (
        <span
          aria-hidden="true"
          dir="rtl"
          className="min-w-0 truncate text-[var(--muted)]"
        >
          <bdi dir="ltr">
            {pathParts.truncated ? "…/" : ""}
            {pathParts.parents.join("/")}/
          </bdi>
        </span>
      ) : null}
      <strong className="min-w-0 max-w-full shrink-0 font-semibold [overflow-wrap:anywhere]">
        {pathParts?.fileName ?? source.fileName ?? source.label}
      </strong>
    </span>
  );
}
