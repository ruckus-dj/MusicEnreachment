import { expect, it } from "vitest";
import {
  entityRematchOldMBID,
  parseRematchTarget,
  rematchOldMBID,
} from "./libraryReleaseRematchIdentity";

const old = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa";
const other = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb";
const links = [{ provider_code: "musicbrainz", provider_key: old }];

it("requires a unique bound key and a durable blocking issue", () => {
  expect(rematchOldMBID(links, { status: "not_found" })).toBeUndefined();
  expect(
    rematchOldMBID(links, { status: "not_found", can_rematch: true }),
  ).toBe(old);
  expect(
    rematchOldMBID(links, { status: "replacement_pending" }),
  ).toBeUndefined();
  expect(
    rematchOldMBID(links, {
      status: "replacement_pending",
      can_rematch: true,
    }),
  ).toBe(old);
  expect(
    rematchOldMBID(
      [...links, { provider_code: "musicbrainz", provider_key: other }],
      { status: "not_found", can_rematch: true },
    ),
  ).toBeUndefined();
});

it("requires explicit entity rematch eligibility", () => {
  expect(entityRematchOldMBID(links, { status: "not_found" })).toBeUndefined();
  expect(
    entityRematchOldMBID(links, { status: "not_found", can_rematch: false }),
  ).toBeUndefined();
  expect(
    entityRematchOldMBID(links, {
      status: "replacement_pending",
      can_rematch: true,
    }),
  ).toBe(old);
});

it("accepts only exact IDs or release pages on the configured website", () => {
  const base = "https://example.test/music";
  expect(parseRematchTarget(other.toUpperCase(), base)).toBe(other);
  expect(parseRematchTarget(`${base}/release/${other}`, base)).toBe(other);
  expect(
    parseRematchTarget(`https://evil.test/music/release/${other}`, base),
  ).toBeUndefined();
  expect(
    parseRematchTarget(`${base}/release-group/${other}`, base),
  ).toBeUndefined();
  expect(
    parseRematchTarget(`${base}/release/${other}?x=1`, base),
  ).toBeUndefined();
});
