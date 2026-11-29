import { describe, expect, it } from "vitest";
import { formatSourceAvailability } from "./sourceAvailability";

describe("formatSourceAvailability", () => {
  it("shows available sources out of the total", () => {
    expect(formatSourceAvailability(2, 1)).toBe("1/2");
  });

  it("keeps a known total when availability is unknown", () => {
    expect(formatSourceAvailability(2, undefined)).toBe("—/2");
  });

  it("collapses two unknown counts to one em dash", () => {
    expect(formatSourceAvailability(undefined, undefined)).toBe("—");
  });

  it("keeps known zero values", () => {
    expect(formatSourceAvailability(0, 0)).toBe("0/0");
  });

  it("keeps a known available count when the total is unknown", () => {
    expect(formatSourceAvailability(undefined, 1)).toBe("1/—");
  });
});
