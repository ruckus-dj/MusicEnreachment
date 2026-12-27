import { expect, it } from "vitest";
import { incomingFixtures, providerReleases } from "../incoming/incomingModel";
import { sameEdition } from "../library/catalogData";
import { releaseMusicBrainzHref } from "../library/musicBrainzLinks";
import { prepareDemoMatchingEdition } from "./matchingEditionPreparation";
import {
  projectEditions,
  searchDemoMatchingEditions,
} from "./matchingEditionSearch";
import { matchingPage, searchMatchingReleases } from "./matchingSearch";

it("requires an explicit query and never matches internal identities", () => {
  expect(
    searchMatchingReleases(
      "Northern Lines",
      providerReleases,
      incomingFixtures.artists,
    ),
  ).toEqual(
    expect.arrayContaining([
      expect.objectContaining({ id: "p-north" }),
      expect.objectContaining({ id: "p-japan" }),
    ]),
  );
  expect(
    searchMatchingReleases(
      "release not in fixtures",
      providerReleases,
      incomingFixtures.artists,
    ),
  ).toEqual([]);
  expect(
    searchMatchingReleases(
      "p-north",
      providerReleases,
      incomingFixtures.artists,
    ),
  ).toEqual([]);
});

it("matches every token across credits, title and available edition details", async () => {
  const ids = (query: string) =>
    searchMatchingReleases(
      query,
      providerReleases,
      incomingFixtures.artists,
    ).map((release) => release.id);
  expect(ids("Mira Vale Northern")).toEqual(
    expect.arrayContaining(["p-north", "p-japan"]),
  );
  expect(ids("Field Records FR-021-JP")).toEqual(["p-japan"]);
  expect(ids("Mira JP")).toEqual(["p-japan"]);
  const editions = projectEditions(providerReleases, true);
  const orbit = editions.find((item) => item.provider === "Orbit");
  const original = editions.find((item) => item.id === "p-north");
  if (!orbit || !original) throw new Error("Missing catalog pair");
  expect(orbit.providerId).toBe(original.providerId);
  expect(orbit.id).not.toBe(original.id);
  expect(sameEdition(orbit, original)).toBe(false);
  expect(sameEdition(orbit, orbit)).toBe(true);
  expect(
    releaseMusicBrainzHref("https://musicbrainz.org", orbit),
  ).toBeUndefined();
  expect(orbit.tracks[0].id).not.toBe(original.tracks[0].id);
  const search = (query: string, catalog?: string) =>
    searchDemoMatchingEditions(
      { query, catalog, offset: 0, limit: 1 },
      editions,
      incomingFixtures.artists,
      "https://musicbrainz.org",
      [],
    );
  expect(search("Northern Lines", "Orbit").items[0].id).toBe(orbit.id);
  const page = search("Northern Lines");
  expect(page.count).toBeGreaterThan(1);
  expect(page.items).toHaveLength(1);
  const href = page.items[0].href;
  if (!href) throw new Error("Missing edition link");
  expect(search(href).items).toEqual(page.items);
  expect(
    await prepareDemoMatchingEdition(
      { value: href },
      editions,
      "https://musicbrainz.org",
    ),
  ).toEqual({ provider: "MusicBrainz", id: page.items[0].id });
  expect(search(href, "Local").invalidLink).toBe(true);
  expect(search("https://example.org/Northern").invalidLink).toBe(true);

  const credited = {
    ...providerReleases[0],
    credits: [
      { artistId: "mira", credit: "Mira Vale", joinPhrase: " & " },
      { artistId: "arden", credit: "Arden Trio", joinPhrase: "" },
    ],
  };
  expect(
    searchMatchingReleases(
      "Mira Vale & Arden Trio",
      [credited],
      incomingFixtures.artists,
    ),
  ).toEqual([credited]);
});

it("pages search results with a default size of ten", () => {
  expect(
    matchingPage(
      Array.from({ length: 21 }, (_, index) => index),
      1,
    ),
  ).toEqual({
    items: [10, 11, 12, 13, 14, 15, 16, 17, 18, 19],
    page: 1,
    pageCount: 3,
  });
});
