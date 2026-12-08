import type { Locale } from "../../i18n/types";
import type {
  LocalCatalogArtistEditorActor,
  LocalCatalogRecordingEditorActor,
  LocalCatalogReleaseEditorActor,
} from "./LocalCatalogScreenView";
import type { LocalCatalogType } from "./localCatalogRoute";
import type { OwnCatalogDetailsViewProps } from "./OwnCatalogDetailsView";
import type { OwnCatalogListRow } from "./OwnCatalogList";

type Result<T> = T | Promise<T>;

export type OwnCatalogListRequest = {
  type: LocalCatalogType;
  query: string;
  limit: number;
  offset: number;
};

export type OwnCatalogDetailRequest = { type: LocalCatalogType; id: string };
export type OwnCatalogDraftRequest = { type: LocalCatalogType };
export type OwnCatalogRow = Omit<OwnCatalogListRow, "onOpen">;
export type OwnCatalogPage = { rows: readonly OwnCatalogRow[]; total: number };

export type OwnCatalogSaveResult = {
  id: string;
  /** Optional authoritative snapshot returned by a successful update. */
  detail?: OwnCatalogDetail;
};

type Draft<T> = (draft: T) => Result<OwnCatalogSaveResult>;

export type OwnCatalogEditorDraft =
  | {
      kind: "artists";
      initialValues?: LocalCatalogArtistEditorActor["initialValues"];
      save: Draft<Parameters<LocalCatalogArtistEditorActor["onSave"]>[0]>;
    }
  | {
      kind: "recordings";
      initialValues?: LocalCatalogRecordingEditorActor["initialValues"];
      save: Draft<Parameters<LocalCatalogRecordingEditorActor["onSave"]>[0]>;
    }
  | {
      kind: "releases";
      initialValues?: LocalCatalogReleaseEditorActor["initialValues"];
      artists?: LocalCatalogReleaseEditorActor["artists"];
      recordings?: LocalCatalogReleaseEditorActor["recordings"];
      save: Draft<Parameters<LocalCatalogReleaseEditorActor["onSave"]>[0]>;
    };

export type OwnCatalogDetail = {
  title: string;
  facts: Extract<
    OwnCatalogDetailsViewProps["body"],
    { kind: "record" }
  >["facts"];
  tracks?: Extract<
    OwnCatalogDetailsViewProps["body"],
    { kind: "record" }
  >["tracks"];
  /** The loaded record can supply a draft without a second detail request. */
  prepareEdit?: () => OwnCatalogEditorDraft;
};

/** Reads and writes Local catalog records only; the UI owns request timing and navigation. */
export type OwnCatalogAdapter = Pick<
  LocalCatalogReleaseEditorActor,
  | "findArtists"
  | "findRecordings"
  | "saveArtist"
  | "saveRecording"
  | "useGenreCatalog"
> &
  Partial<Pick<LocalCatalogReleaseEditorActor, "artists" | "recordings">> & {
    pageSize: number;
    /** Change when externally updated data needs to be read again. */
    revision?: unknown;
    noticeDescription?: Readonly<Record<Locale, string>>;
    list: (
      request: OwnCatalogListRequest,
      signal: AbortSignal,
    ) => Result<OwnCatalogPage>;
    read: (
      request: OwnCatalogDetailRequest,
      signal: AbortSignal,
    ) => Result<OwnCatalogDetail | undefined>;
    prepareCreate: (request: OwnCatalogDraftRequest) => OwnCatalogEditorDraft;
  };
