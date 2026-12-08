import { useId, useLayoutEffect, useRef, useState } from "react";
import { AppButton as Button } from "../../components/AppButton";
import type { Locale } from "../../i18n/types";
import {
  ContributorRoleSectionView,
  type ContributorRowItem,
  ContributorRowView,
} from "./ContributorRowView";
import { MetadataCardActions } from "./MetadataCardActions";
import {
  MetadataBasicsSection,
  type MetadataFieldDescriptor,
  MetadataFieldGroup,
} from "./MetadataFieldPresentation";
import { MovementFieldsView } from "./MovementFieldsView";
import {
  ArtistCreditRowsEditorView,
  type ArtistCreditRowsEditorViewProps,
} from "./metadata/ArtistCreditRowsEditorView";
import { ContributorArtistLinkNotice } from "./metadata/ContributorArtistLinkNotice";
import {
  ContributorModeControlView,
  type ContributorModeControlViewProps,
} from "./metadata/ContributorModeControlView";
import {
  ContributorRoleControlView,
  type ContributorRoleControlViewProps,
} from "./metadata/ContributorRoleControlView";
import {
  MetadataEditorNoticesView,
  type MetadataEditorNoticesViewProps,
} from "./metadata/MetadataEditorNoticesView";
import {
  MetadataGenrePickerOutlet,
  type MetadataGenrePickerSource,
} from "./metadata/MetadataGenrePickerOutlet";
import {
  MetadataGenreSectionView,
  type MetadataGenreSectionViewProps,
} from "./metadata/MetadataGenreSectionView";
import {
  type MetadataProviderLink,
  MetadataProviderLinks,
} from "./metadata/MetadataProviderLinks";
import {
  applyMetadataEditorFocus,
  type MetadataEditorFocusRequest,
} from "./metadata/metadataEditorFocus";
import {
  StructuredMetadataFieldView,
  type StructuredMetadataFieldViewProps,
} from "./metadata/StructuredMetadataFieldView";
import {
  ProviderGenreBaselineRow,
  type ProviderGenreBaselineValue,
} from "./ProviderGenreBaselineRow";
import { type WorkRowDraft, WorkRowsView } from "./WorkRowsView";
import { WorksMovementSectionView } from "./WorksMovementSectionView";

export type MetadataEditorLabels = {
  foreignFields: string;
  noCredits: string;
  linkedArtist: string;
  unlinked: string;
  creditName: string;
  artistMusicBrainz: string;
  joinPhrase: string;
  artistSort: string;
  moveUp: string;
  moveDown: string;
  remove: string;
  addArtist: string;
  contributorName: string;
  contributorMusicBrainz: string;
  instrument: string;
  addContributor: string;
  addRole: string;
  selectRole: string;
  nameRequired: string;
};

export type MetadataEditorBasicsView = {
  fields: MetadataFieldDescriptor[];
  genreKey?: string;
  genreControl?:
    | MetadataGenrePickerSource
    | { kind: "section"; model: Omit<MetadataGenreSectionViewProps, "locale"> };
};

type MetadataEditorCreditView = {
  uiKey: string;
  artistId: string;
  creditName: string;
  joinPhrase: string;
  mbid: string;
  displayName: string;
  sortName: string;
};

export type MetadataEditorArtistsView = {
  groupLabel: string;
  compositionLabel: string;
  hint: string;
  creditKeys: readonly string[];
  sortFieldKey: string;
  summaryCredits: readonly MetadataEditorCreditView[];
  compositionCredits: readonly MetadataEditorCreditView[];
  creditCount: number;
  artistOptions: readonly { id: string; name: string }[];
  editing: boolean;
  readOnly: boolean;
  showRowActions: boolean;
  showAdd: boolean;
  onChangeArtist: (index: number, artistId: string) => void;
  onChangeCreditName: (index: number, value: string) => void;
  onChangeJoinPhrase: (index: number, value: string) => void;
  onMove: (index: number, delta: number) => void;
  onRemove: (index: number) => void;
  onAdd: () => void;
};

export type MetadataEditorContributorPatch = {
  name?: string;
  mbid?: string;
  sortName?: string;
  instrument?: string;
};

export type MetadataEditorContributorView = {
  uiKey: string;
  name: string;
  mbid?: string;
  sortName?: string;
  instrument?: string;
  nameKey: string;
  nameRequired?: boolean;
  nameError?: string;
  mbidKey?: string;
  sortKey?: string;
  sortLabel?: string;
  showInstrument: boolean;
  roleControl?: Omit<ContributorRoleControlViewProps, "locale" | "inputId">;
  artistLink?: boolean;
};

export type MetadataEditorRoleView = {
  role: string;
  label: string;
  contributors: readonly MetadataEditorContributorView[];
  contributorCount: number;
  editing: boolean;
  onChange: (index: number, patch: MetadataEditorContributorPatch) => void;
  onMove: (index: number, delta: number) => void;
  onRemove: (index: number) => void;
  onAdd: () => string | undefined;
};

export type MetadataEditorRolesView = {
  label: string;
  summary: string;
  dataKeys: readonly string[];
  roles: readonly MetadataEditorRoleView[];
  roleOptions: readonly { role: string; label: string }[];
  addRoleLabel: string;
  selectRoleLabel: string;
  editing: boolean;
  onAddRole: (role: string) => string | undefined;
  modeControl?: Omit<ContributorModeControlViewProps, "locale" | "inputId">;
  emptyText?: string;
};

export type MetadataEditorWorksView = {
  rows: readonly WorkRowDraft[];
  editing: boolean;
  disabled: boolean;
  onChange: (rows: WorkRowDraft[]) => void;
  onAdd: () => void;
};

export type MetadataEditorMovementView = {
  value: { name: string; count: string; number: string };
  editing: boolean;
  disabled: boolean;
  onChange: (field: "name" | "count" | "number", value: string) => void;
};

export type MetadataEditorWorksMovementView = {
  label: string;
  summary: string;
  worksLabel: string;
  movementLabel: string;
  worksDataKeys?: string[];
  movementDataKeys: string[];
  works?: MetadataEditorWorksView;
  movement?: MetadataEditorMovementView;
  structuredWorks?: Omit<
    Extract<StructuredMetadataFieldViewProps, { field: "works" }>,
    "locale" | "field"
  >;
  structuredMovement?: Omit<
    Extract<StructuredMetadataFieldViewProps, { field: "movement" }>,
    "locale" | "field"
  >;
};

export type MetadataEditorSectionView = {
  key: string;
  label: string;
  summary: string;
  fields: MetadataFieldDescriptor[];
};

export type MetadataEditorExtrasView = {
  label: string;
  summary: string;
  fields: MetadataFieldDescriptor[];
};

export type MetadataEditorSaveResult =
  | { kind: "saved" | "unchanged" | "failed" | "blocked" }
  | { kind: "invalid-field"; key: string }
  | { kind: "invalid-contributor"; rowKey: string };

export type MetadataEditorModel = {
  locale: Locale;
  labels: MetadataEditorLabels;
  label: string;
  saving: boolean;
  canBeginDraft: boolean;
  canSaveDraft: boolean;
  hideActions: boolean;
  beginDraft: () => boolean;
  saveDraft: () => MetadataEditorSaveResult | Promise<MetadataEditorSaveResult>;
  discardDraft: () => boolean;
  cancelOnEscape?: boolean;
  showForeignFieldsNotice: boolean;
  basics?: MetadataEditorBasicsView;
  providerGenreBaseline?: ProviderGenreBaselineValue | null;
  providerLinks?: readonly MetadataProviderLink[];
  artists?: MetadataEditorArtistsView;
  artistCredits?: {
    label: string;
    editor: Omit<ArtistCreditRowsEditorViewProps, "locale">;
  };
  roles?: MetadataEditorRolesView;
  worksMovement?: MetadataEditorWorksMovementView;
  sections: readonly MetadataEditorSectionView[];
  lyrics: readonly MetadataEditorSectionView[];
  extras?: MetadataEditorExtrasView;
  notices?: Omit<MetadataEditorNoticesViewProps, "locale">;
  error?: string;
};

export type MetadataEditorViewProps = MetadataEditorModel & {
  editing: boolean;
  onEditingChange: (editing: boolean) => void;
};

const inputClass =
  "h-8 min-w-0 w-full rounded-[var(--control-radius)] border border-[var(--line)] bg-[var(--surface)] px-3 text-sm text-[var(--ink)] outline-none focus-visible:ring-2 focus-visible:ring-[var(--focus)] read-only:border-transparent read-only:bg-transparent";
const disclosureSummaryClass =
  "w-full cursor-pointer rounded border border-[var(--line)] p-2 text-sm font-semibold hover:bg-[var(--raised)] focus-visible:outline-2 focus-visible:outline-[var(--focus)] focus-visible:outline-offset-2";

function marker(keys: readonly string[]) {
  return { "data-metadata-keys": keys.join(",") };
}

function KeyInput({
  fieldKey,
  label,
  value,
  readOnly,
  onChange,
  type = "text",
}: {
  fieldKey?: string;
  label: string;
  value: string;
  readOnly: boolean;
  onChange: (value: string) => void;
  type?: string;
}) {
  return (
    <label className="grid min-w-0 gap-1 text-xs text-[var(--muted)]">
      <span>{label}</span>
      <input
        {...(fieldKey ? marker([fieldKey]) : {})}
        aria-label={label}
        className={inputClass}
        readOnly={readOnly}
        type={type}
        value={value}
        onChange={(event) => onChange(event.target.value)}
      />
    </label>
  );
}

/**
 * Copy-ready metadata editor card composition.
 *
 * The provider owns draft state, normalisation, validation and save/cancel.
 * This module owns focus and the complete card markup, including scalar field
 * descriptors, artist credits, grouped contributor roles, works and movement,
 * lyrics, extra tags and notices, and renders the prepared genre picker model.
 */
export function MetadataEditorView({
  locale,
  labels,
  label,
  editing,
  saving,
  canBeginDraft,
  canSaveDraft,
  hideActions,
  beginDraft,
  saveDraft,
  discardDraft,
  onEditingChange,
  cancelOnEscape,
  showForeignFieldsNotice,
  basics,
  providerGenreBaseline,
  artists,
  artistCredits,
  roles,
  worksMovement,
  sections,
  lyrics,
  extras,
  notices,
  providerLinks,
  error,
}: MetadataEditorViewProps) {
  const contributorPrefix = useId();
  const editorRef = useRef<HTMLElement>(null);
  const actionsRef = useRef<HTMLDivElement>(null);
  const [focusRequest, setFocusRequest] =
    useState<MetadataEditorFocusRequest | null>(null);
  const handledFocus = useRef<MetadataEditorFocusRequest>(null);
  useLayoutEffect(() => {
    const editor = editorRef.current;
    if (!editor || handledFocus.current === focusRequest) return;
    handledFocus.current = focusRequest;
    if (!focusRequest) return;
    const focus = () => {
      if (editorRef.current !== editor || handledFocus.current !== focusRequest)
        return;
      applyMetadataEditorFocus(
        editor,
        actionsRef.current,
        contributorPrefix,
        focusRequest,
      );
    };
    if (focusRequest.kind === "contributor") focus();
    else requestAnimationFrame(focus);
  }, [contributorPrefix, focusRequest]);

  const editOrSave = async () => {
    setFocusRequest(null);
    if (!editing) {
      if (beginDraft()) onEditingChange(true);
      return;
    }
    const result = await saveDraft();
    if (result.kind === "saved" || result.kind === "unchanged")
      onEditingChange(false);
    else if (
      result.kind === "invalid-field" ||
      result.kind === "invalid-contributor"
    )
      setFocusRequest(result);
  };
  const cancel = () => {
    if (!discardDraft()) return;
    onEditingChange(false);
    setFocusRequest({ kind: "restore-action", fallback: "editor" });
  };
  const focusAddedContributor = (rowKey: string | undefined) => {
    if (rowKey)
      setFocusRequest({ kind: "contributor", rowKey, control: "name" });
  };

  const genreControl = basics?.genreControl;
  const genre = genreControl ? (
    "kind" in genreControl ? (
      <MetadataGenreSectionView {...genreControl.model} locale={locale} />
    ) : (
      <MetadataGenrePickerOutlet source={genreControl} />
    )
  ) : null;
  return (
    <section
      ref={editorRef}
      aria-label={label}
      tabIndex={-1}
      className="grid min-w-0 gap-3 rounded-[var(--control-radius)] border border-[var(--line)] bg-[var(--surface)] p-3"
      onKeyDown={(event) => {
        if (!cancelOnEscape || !editing || saving || event.key !== "Escape")
          return;
        event.preventDefault();
        event.stopPropagation();
        cancel();
      }}
    >
      <MetadataCardActions
        locale={locale}
        title={label}
        editing={editing}
        saving={saving}
        editOrSaveDisabled={editing ? !canSaveDraft : !canBeginDraft}
        hidden={hideActions}
        actionsRef={actionsRef}
        onEditOrSave={() => void editOrSave()}
        onCancel={cancel}
      />
      {showForeignFieldsNotice && (
        <p className="m-0 text-xs text-[var(--muted)]">
          {labels.foreignFields}
        </p>
      )}
      {basics && (
        <MetadataBasicsSection locale={locale} fields={basics.fields}>
          {genre ? (
            basics.genreKey ? (
              <div key={basics.genreKey} {...marker([basics.genreKey])}>
                {genre}
              </div>
            ) : (
              genre
            )
          ) : null}
        </MetadataBasicsSection>
      )}
      <ProviderGenreBaselineRow
        baseline={providerGenreBaseline}
        locale={locale}
      />
      {artistCredits && (
        <details className="min-w-0 rounded border border-[var(--line)]">
          <summary className="cursor-pointer px-3 py-2 text-sm font-medium">
            {artistCredits.label}
          </summary>
          <div className="grid min-w-0 gap-2 p-2">
            <ArtistCreditRowsEditorView
              {...artistCredits.editor}
              locale={locale}
            />
          </div>
        </details>
      )}
      {artists && (
        <div className="grid gap-2 rounded border border-[var(--line)] p-2">
          <div className="flex flex-wrap items-center gap-2 text-sm">
            <strong>{artists.groupLabel}</strong>
            <span className="flex flex-wrap items-center text-[var(--muted)]">
              {artists.summaryCredits.length ? (
                artists.summaryCredits.map((credit) => (
                  <span key={credit.uiKey}>
                    {credit.displayName}
                    {credit.joinPhrase}
                  </span>
                ))
              ) : (
                <span>{labels.noCredits}</span>
              )}
            </span>
          </div>
          <details>
            <summary className="cursor-pointer text-xs text-[var(--muted)]">
              {artists.compositionLabel}
            </summary>
            <section
              {...marker(artists.creditKeys)}
              className="grid gap-2 rounded border border-[var(--line)] p-2"
            >
              {artists.compositionCredits.map((credit, index) => (
                <div
                  key={credit.uiKey}
                  className="grid min-w-0 gap-2 sm:grid-cols-2 lg:grid-cols-4"
                >
                  <label className="grid gap-1 text-xs text-[var(--muted)]">
                    <span>{labels.linkedArtist}</span>
                    <select
                      {...marker([artists.creditKeys[0] ?? ""])}
                      aria-label={`${labels.linkedArtist} ${index + 1}`}
                      className={inputClass}
                      disabled={
                        !artists.editing || !artists.artistOptions.length
                      }
                      value={credit.artistId}
                      onChange={(event) =>
                        artists.onChangeArtist(index, event.target.value)
                      }
                    >
                      <option value="">{labels.unlinked}</option>
                      {artists.artistOptions.map((artist) => (
                        <option key={artist.id} value={artist.id}>
                          {artist.name}
                        </option>
                      ))}
                    </select>
                  </label>
                  <KeyInput
                    fieldKey={artists.creditKeys[0]}
                    label={labels.creditName}
                    value={credit.creditName}
                    readOnly={!artists.editing}
                    onChange={(creditName) =>
                      artists.onChangeCreditName(index, creditName)
                    }
                  />
                  <KeyInput
                    fieldKey={artists.creditKeys[2]}
                    label={labels.artistMusicBrainz}
                    value={credit.mbid}
                    readOnly
                    onChange={() => undefined}
                  />
                  <KeyInput
                    fieldKey="credit-joinphrase"
                    label={labels.joinPhrase}
                    value={credit.joinPhrase}
                    readOnly={!artists.editing}
                    onChange={(joinPhrase) =>
                      artists.onChangeJoinPhrase(index, joinPhrase)
                    }
                  />
                  <KeyInput
                    fieldKey={artists.sortFieldKey}
                    label={labels.artistSort}
                    value={credit.sortName}
                    readOnly
                    onChange={() => undefined}
                  />
                  {artists.showRowActions && (
                    <div className="flex gap-1">
                      <Button
                        aria-label={`${labels.moveUp} ${labels.artistSort} ${index + 1}`}
                        isDisabled={index === 0}
                        onPress={() => artists.onMove(index, -1)}
                      >
                        ↑
                      </Button>
                      <Button
                        aria-label={`${labels.moveDown} ${labels.artistSort} ${index + 1}`}
                        isDisabled={index === artists.creditCount - 1}
                        onPress={() => artists.onMove(index, 1)}
                      >
                        ↓
                      </Button>
                      <Button
                        aria-label={`${labels.remove} ${artists.groupLabel} ${index + 1}`}
                        onPress={() => artists.onRemove(index)}
                      >
                        {labels.remove}
                      </Button>
                    </div>
                  )}
                </div>
              ))}
              {artists.showAdd && (
                <Button className="justify-self-start" onPress={artists.onAdd}>
                  {labels.addArtist}
                </Button>
              )}
              <p className="m-0 text-xs text-[var(--muted)]">{artists.hint}</p>
            </section>
          </details>
        </div>
      )}
      <div data-metadata-sections className="grid min-w-0 grid-cols-1 gap-2">
        {roles && (
          <details className="min-w-0">
            <summary className={disclosureSummaryClass}>
              {roles.label} · {roles.summary}
            </summary>
            <section
              {...marker(roles.dataKeys)}
              className="grid gap-2 rounded border border-[var(--line)] p-2"
            >
              {roles.roles.length === 0 && roles.emptyText && (
                <p className="m-0 text-sm text-[var(--muted)]">
                  {roles.emptyText}
                </p>
              )}
              {roles.roles.map((role) => (
                <ContributorRoleSectionView key={role.role} label={role.label}>
                  {role.contributors.map((contributor, index) => {
                    const items: ContributorRowItem[] = [
                      {
                        key: "name",
                        id: `${contributorPrefix}-${contributor.uiKey}-name`,
                        label: labels.contributorName,
                        value: contributor.name,
                        dataKeys: [contributor.nameKey],
                        readOnly: !role.editing,
                        disabled: saving,
                        required: contributor.nameRequired,
                        error: contributor.nameError,
                        onChange: (name: string) =>
                          role.onChange(index, { name }),
                      },
                      ...(contributor.roleControl
                        ? [
                            {
                              kind: "slot" as const,
                              key: "role",
                              content: (
                                <ContributorRoleControlView
                                  {...contributor.roleControl}
                                  inputId={`${contributorPrefix}-${contributor.uiKey}-role`}
                                  locale={locale}
                                  onChange={(next) => {
                                    contributor.roleControl?.onChange(next);
                                    setFocusRequest({
                                      kind: "contributor",
                                      rowKey: contributor.uiKey,
                                      control: "role",
                                    });
                                  }}
                                />
                              ),
                            },
                          ]
                        : []),
                      ...(contributor.mbidKey
                        ? [
                            {
                              key: "mbid",
                              label: labels.contributorMusicBrainz,
                              value: contributor.mbid ?? "",
                              dataKeys: [contributor.mbidKey],
                              readOnly: !role.editing,
                              disabled: saving,
                              onChange: (mbid: string) =>
                                role.onChange(index, { mbid }),
                            },
                          ]
                        : []),
                      ...(contributor.sortKey
                        ? [
                            {
                              key: "sort",
                              label: contributor.sortLabel ?? "",
                              value: contributor.sortName ?? "",
                              dataKeys: [contributor.sortKey],
                              readOnly: !role.editing,
                              disabled: saving,
                              onChange: (sortName: string) =>
                                role.onChange(index, { sortName }),
                            },
                          ]
                        : []),
                      ...(contributor.showInstrument
                        ? [
                            {
                              key: "instrument",
                              label: labels.instrument,
                              value: contributor.instrument ?? "",
                              readOnly: !role.editing,
                              disabled: saving,
                              onChange: (instrument: string) =>
                                role.onChange(index, { instrument }),
                            },
                          ]
                        : []),
                      ...(contributor.artistLink
                        ? [
                            {
                              kind: "slot" as const,
                              key: "artist-link",
                              content: (
                                <ContributorArtistLinkNotice locale={locale} />
                              ),
                            },
                          ]
                        : []),
                    ];
                    return (
                      <fieldset
                        key={contributor.uiKey}
                        className="m-0 grid min-w-0 gap-2 border-0 p-0 sm:grid-cols-2 lg:grid-cols-4"
                        aria-label={`${role.label} ${index + 1}`}
                      >
                        <ContributorRowView
                          items={items}
                          actions={
                            role.editing
                              ? {
                                  moveUp: {
                                    label: `${labels.moveUp}: ${role.label} ${index + 1}`,
                                    disabled: saving || index === 0,
                                    onPress: () => role.onMove(index, -1),
                                  },
                                  moveDown: {
                                    label: `${labels.moveDown}: ${role.label} ${index + 1}`,
                                    disabled:
                                      saving ||
                                      index === role.contributorCount - 1,
                                    onPress: () => role.onMove(index, 1),
                                  },
                                  remove: {
                                    label: `${labels.remove} ${role.label} ${index + 1}`,
                                    text: labels.remove,
                                    disabled: saving,
                                    onPress: () => role.onRemove(index),
                                  },
                                }
                              : undefined
                          }
                        />
                      </fieldset>
                    );
                  })}
                  {role.editing && (
                    <Button
                      className="justify-self-start"
                      isDisabled={saving}
                      onPress={() => focusAddedContributor(role.onAdd())}
                    >
                      {labels.addContributor}
                    </Button>
                  )}
                </ContributorRoleSectionView>
              ))}
              {roles.editing && roles.roleOptions.length > 0 && (
                <label className="grid max-w-sm gap-1 text-xs text-[var(--muted)]">
                  <span>{roles.addRoleLabel}</span>
                  <select
                    aria-label={roles.addRoleLabel}
                    className={inputClass}
                    value=""
                    disabled={saving}
                    onChange={(event) => {
                      if (event.target.value)
                        focusAddedContributor(
                          roles.onAddRole(event.target.value),
                        );
                    }}
                  >
                    <option value="">{roles.selectRoleLabel}</option>
                    {roles.roleOptions.map((option) => (
                      <option key={option.role} value={option.role}>
                        {option.label}
                      </option>
                    ))}
                  </select>
                </label>
              )}
              {roles.modeControl && (
                <ContributorModeControlView
                  {...roles.modeControl}
                  inputId={`${contributorPrefix}-mode`}
                  locale={locale}
                />
              )}
            </section>
          </details>
        )}
        {worksMovement && (
          <WorksMovementSectionView
            label={worksMovement.label}
            summary={worksMovement.summary}
            worksLabel={worksMovement.worksLabel}
            movementLabel={worksMovement.movementLabel}
            worksDataKeys={worksMovement.worksDataKeys}
            movementDataKeys={worksMovement.movementDataKeys}
            works={
              worksMovement.structuredWorks ? (
                <StructuredMetadataFieldView
                  {...worksMovement.structuredWorks}
                  field="works"
                  locale={locale}
                />
              ) : worksMovement.works ? (
                <WorkRowsView
                  locale={locale}
                  rows={worksMovement.works.rows}
                  editing={worksMovement.works.editing}
                  disabled={worksMovement.works.disabled}
                  editableMbid
                  titleDataKey="work"
                  mbidDataKey="musicbrainz_workid"
                  onChange={worksMovement.works.onChange}
                  onAdd={worksMovement.works.onAdd}
                />
              ) : undefined
            }
            movement={
              worksMovement.structuredMovement ? (
                <StructuredMetadataFieldView
                  {...worksMovement.structuredMovement}
                  field="movement"
                  locale={locale}
                />
              ) : worksMovement.movement ? (
                <MovementFieldsView
                  locale={locale}
                  value={worksMovement.movement.value}
                  editing={worksMovement.movement.editing}
                  disabled={worksMovement.movement.disabled}
                  onChange={worksMovement.movement.onChange}
                />
              ) : undefined
            }
          />
        )}
        {sections.map((section) => (
          <MetadataFieldGroup
            key={section.key}
            label={section.label}
            summary={section.summary}
            columns={4}
            heading
            fields={section.fields}
          />
        ))}
        {lyrics.map((section) => (
          <MetadataFieldGroup
            key={section.key}
            label={section.label}
            summary={section.summary}
            columns={1}
            fields={section.fields}
          />
        ))}
        {extras && (
          <MetadataFieldGroup
            label={extras.label}
            summary={extras.summary}
            columns={4}
            fields={extras.fields}
          />
        )}
      </div>
      <MetadataProviderLinks locale={locale} links={providerLinks} />
      {notices && <MetadataEditorNoticesView {...notices} locale={locale} />}
      {error && (
        <p role="alert" className="m-0 text-sm text-[var(--error)]">
          {error}
        </p>
      )}
    </section>
  );
}
