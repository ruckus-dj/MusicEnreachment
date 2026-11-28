// Illustrative square crops of public-domain works, not real release artwork.
const samples = new Map<string, string>([
  ["north", new URL("./album-cover-samples/north.webp", import.meta.url).href],
  ["hours", new URL("./album-cover-samples/hours.webp", import.meta.url).href],
  ["rooms", new URL("./album-cover-samples/rooms.webp", import.meta.url).href],
  [
    "signals",
    new URL("./album-cover-samples/signals.webp", import.meta.url).href,
  ],
]);

export function albumCoverSample(id: string): string | undefined {
  return samples.get(id);
}
