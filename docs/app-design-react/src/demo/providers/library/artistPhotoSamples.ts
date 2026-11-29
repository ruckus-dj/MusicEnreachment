import type { LibraryArtistPhoto } from "../../../ui/features/library/LibraryArtistPhoto";

// Public-domain portraits illustrate the layout for fictional catalogue entries.
const samples: Record<
  string,
  LibraryArtistPhoto & { subject: { en: string; ru: string } }
> = {
  mira: {
    src: new URL("./artist-photo-samples/nina.webp", import.meta.url).href,
    subject: { en: "Nina Simone", ru: "Нина Симон" },
    author: "Ron Kroon / Anefo",
    license: "CC0",
    licenseUrl: "https://creativecommons.org/publicdomain/zero/1.0/",
    sourceUrl:
      "https://commons.wikimedia.org/wiki/File:Nina_Simone_1965_-_restoration1.jpg",
  },
  arden: {
    src: new URL("./artist-photo-samples/monk.webp", import.meta.url).href,
    subject: { en: "Thelonious Monk", ru: "Телониус Монк" },
    author: "William P. Gottlieb",
    license: "Public Domain",
    sourceUrl:
      "https://commons.wikimedia.org/wiki/File:Thelonious_Monk,_Minton%27s_Playhouse,_New_York,_N.Y.,_ca._Sept._1947_(William_P._Gottlieb_06191).jpg",
  },
};

export function artistPhotoSample(
  id: string,
  locale: "en" | "ru",
): LibraryArtistPhoto | undefined {
  if (!Object.hasOwn(samples, id)) return undefined;

  const { subject, license, ...photo } = samples[id];
  return {
    ...photo,
    caption:
      locale === "ru"
        ? `Демо-фото: ${subject.ru}`
        : `Sample photo: ${subject.en}`,
    license:
      license === "Public Domain" && locale === "ru"
        ? "Общественное достояние"
        : license,
  };
}
