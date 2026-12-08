import type { OperationResponse } from "../../api/generated/client.schemas";

export function toolInstallIdentity(
  operation: OperationResponse,
): { kind: "ffmpeg" | "fpcalc"; release: string } | undefined {
  if (operation.kind !== "install") return undefined;
  const identity = operation.target_identity?.split(":");
  if (
    identity?.length === 5 &&
    (identity[0] === "ffmpeg" || identity[0] === "fpcalc") &&
    identity[1] &&
    identity[2]
  ) {
    return {
      kind: identity[0],
      release: identity[2],
    };
  }
  return undefined;
}
