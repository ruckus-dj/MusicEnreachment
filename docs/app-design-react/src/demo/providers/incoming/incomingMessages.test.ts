import { expect, it } from "vitest";
import { incomingMessage } from "../../../ui/features/incoming/incomingOverviewMessages";

it("translates descriptor-based incoming reasons and notices in both locales", () => {
  expect(incomingMessage("en", "incompleteReason")).toBe(
    "Incomplete release; one track is uncertain",
  );
  expect(incomingMessage("ru", "confidentReason", { count: 8, total: 8 })).toBe(
    "8 / 8: все назначения уверенные",
  );
  expect(incomingMessage("en", "automaticNotice", { count: 3 })).toContain(
    "3 tracks",
  );
  expect(incomingMessage("ru", "automaticNotice", { count: 3 })).toContain(
    "3.",
  );
});
