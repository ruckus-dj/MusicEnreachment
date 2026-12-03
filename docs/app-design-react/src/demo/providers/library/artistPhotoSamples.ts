import type { LibraryArtistPhoto } from "../../../ui/features/library/LibraryArtistPhoto";

// Public-domain portraits illustrate the layout for fictional catalogue entries.
const samples: Record<
  string,
  LibraryArtistPhoto & { subject: { en: string; ru: string } }
> = {
  mira: {
    src: new URL("./artist-photo-samples/nina.webp", import.meta.url).href,
    subject: { en: "Nina Simone", ru: "Нина Симон" },
  },
  arden: {
    src: new URL("./artist-photo-samples/monk.webp", import.meta.url).href,
    subject: { en: "Thelonious Monk", ru: "Телониус Монк" },
  },
};

export function artistPhotoSample(
  id: string,
  locale: "en" | "ru",
): LibraryArtistPhoto | undefined {
  if (!Object.hasOwn(samples, id)) return undefined;

  const { subject, src } = samples[id];
  return {
    src,
    caption:
      locale === "ru"
        ? `Демо-фото: ${subject.ru}`
        : `Sample photo: ${subject.en}`,
  };
}
