import { useId, useMemo, useState } from "react";
import { AppButton } from "../../components/AppButton";
import {
	type MatchingBoardSource,
	MatchingBoardSourceLabel,
	MatchingBoardSourcePath,
} from "./MatchingBoardSourceLabel";
import { MatchingDropZone, MatchingFileDragHandle } from "./MatchingDnD";
import { MatchingSourceSortSelect } from "./MatchingSourceSortSelect";
import { matchingBoardMessages } from "./matchingBoardMessages";
import {
	matchingBoardClass,
	matchingBoardClasses,
} from "./matchingBoardStyles";
import {
	matchingBoardAutomaticForRelease,
	matchingBoardPercent,
	matchingBoardSavedScore,
} from "./scoring";
import {
	compareSourceFiles,
	type SourceFileSort,
	sourceOrderKey,
} from "./sourceFileOrder";
import {
	TrackTagOverrides,
	type TrackTagOverridesProps,
} from "./TrackTagOverrides";
import type {
	MatchingWorkspaceAutomaticAssignments,
	MatchingWorkspaceLocale,
	MatchingWorkspaceRelease,
	MatchingWorkspaceSavedScores,
} from "./types";

export type MatchingBoardProps = {
	groupId: string;
	release: MatchingWorkspaceRelease;
	members: readonly string[];
	/** Every group member, including already assigned files. */
	sources: readonly MatchingBoardSource[];
	/** Manual draft assignments, member id to selected release track id. */
	assignments?: Readonly<Record<string, string>>;
	/**
	 * Optional additive track associations, track id to member ids. When given,
	 * occupants come from this map instead of `assignments`, so one member can
	 * appear on several positions. Removing always reports the owning track.
	 */
	associations?: Readonly<Record<string, readonly string[]>> | null;
	automaticAssignments?: MatchingWorkspaceAutomaticAssignments | null;
	savedScores?: MatchingWorkspaceSavedScores | null;
	disabled?: boolean;
	/** Close transient board popups while the host keeps the board mounted hidden. */
	hidden?: boolean;
	inspectedTrackId?: string;
	selectedSourceId?: string | null;
	defaultSelectedSourceId?: string | null;
	/** Controlled free-source ordering shared with the empty board. */
	sourceSort?: SourceFileSort;
	/** Initial free-source ordering when uncontrolled. */
	defaultSourceSort?: SourceFileSort;
	onSourceSortChange?: (sort: SourceFileSort) => void;
	/** Explicit locale; the portable module never reads an app i18n provider. */
	locale: MatchingWorkspaceLocale;
	onSelectedSourceChange?: (memberId: string | null) => void;
	onAssign: (memberId: string, trackId: string) => void;
	onUnassign?: (memberId: string, trackId: string) => void;
	onInspectPosition?: (trackId: string) => void;
	onInspectSource?: (memberId: string) => void;
	/**
	 * Paired inspection of one file and one position. When provided it replaces
	 * the separate source/position callbacks so a single pair can be inspected
	 * without the two handlers racing each other.
	 */
	onInspectPair?: (memberId: string, trackId: string) => void;
	positionTagOverrides?: Readonly<
		Record<string, Omit<TrackTagOverridesProps, "locale">>
	>;
	recordingSearch?: {
		label: string;
		trackIds: readonly string[];
		onOpen: (trackId: string) => void;
	} | null;
	className?: string;
};

function sortedPositions(release: MatchingWorkspaceRelease) {
	return [...(release.positions ?? [])].sort(
		(left, right) =>
			left.medium - right.medium || left.position - right.position,
	);
}

export function MatchingBoard({
	groupId,
	release,
	members,
	sources,
	assignments,
	associations,
	automaticAssignments,
	savedScores,
	disabled = false,
	hidden,
	inspectedTrackId,
	selectedSourceId,
	defaultSelectedSourceId,
	sourceSort,
	defaultSourceSort,
	onSourceSortChange,
	locale,
	onSelectedSourceChange,
	onAssign,
	onUnassign,
	onInspectPosition,
	onInspectSource,
	onInspectPair,
	positionTagOverrides,
	recordingSearch,
	className,
}: MatchingBoardProps) {
	const copy = matchingBoardMessages[locale];
	const baseId = useId();
	const positionsTitleId = `${baseId}-positions`;
	const sourcesTitleId = `${baseId}-sources`;
	const [uncontrolledSelection, setUncontrolledSelection] = useState<
		string | null
	>(defaultSelectedSourceId ?? null);
	const [uncontrolledSourceSort, setUncontrolledSourceSort] =
		useState<SourceFileSort>(defaultSourceSort ?? "track");
	const collator = useMemo(
		() => new Intl.Collator(locale, { numeric: true, sensitivity: "base" }),
		[locale],
	);
	const selectionControlled = selectedSourceId !== undefined;
	const selection = selectionControlled
		? (selectedSourceId ?? null)
		: uncontrolledSelection;

	function setSelection(next: string | null) {
		if (!selectionControlled) setUncontrolledSelection(next);
		onSelectedSourceChange?.(next);
	}

	const sourceSortControlled = sourceSort !== undefined;
	const activeSourceSort = sourceSortControlled
		? sourceSort
		: uncontrolledSourceSort;

	function setSourceSort(next: SourceFileSort) {
		if (!sourceSortControlled) setUncontrolledSourceSort(next);
		onSourceSortChange?.(next);
	}

	const assignmentMap = assignments ?? {};
	const sourceById = new Map(sources.map((source) => [source.id, source]));
	const sourceFor = (memberId: string): MatchingBoardSource =>
		sourceById.get(memberId) ?? { id: memberId, label: memberId };
	const positions = sortedPositions(release);
	const trackIds = new Set(positions.map((position) => position.track_id));
	const mediaCount = new Set(positions.map((position) => position.medium)).size;
	const automaticByMember = matchingBoardAutomaticForRelease(
		automaticAssignments,
		release,
	);
	const automaticByTrack = new Map<string, string[]>();
	for (const memberId of members) {
		const trackId = automaticByMember[memberId];
		if (!trackId || !trackIds.has(trackId)) continue;
		const current = automaticByTrack.get(trackId);
		if (current) current.push(memberId);
		else automaticByTrack.set(trackId, [memberId]);
	}

	function occupantsFor(trackId: string): readonly string[] {
		if (associations) return associations[trackId] ?? [];
		return members.filter((memberId) => assignmentMap[memberId] === trackId);
	}

	const associatedMembers = new Set<string>();
	if (associations) {
		for (const memberIds of Object.values(associations)) {
			for (const memberId of memberIds) associatedMembers.add(memberId);
		}
	}
	const freeMembers = members.filter((memberId) =>
		associations ? !associatedMembers.has(memberId) : !assignmentMap[memberId],
	);
	/*
	 * Sort a copy of the already resolved free rows. Associated/assigned rows,
	 * position order, ids, selection and drag handles are left untouched; the
	 * stable member ids keep focus on the same row while it moves.
	 */
	const freeMembersInOrder = [...freeMembers].sort((left, right) =>
		compareSourceFiles(
			sourceOrderKey(sourceFor(left)),
			sourceOrderKey(sourceFor(right)),
			activeSourceSort,
			collator,
		),
	);
	const selectedSource = selection ? sourceById.get(selection) : undefined;
	const panelClass = matchingBoardClasses(matchingBoardClass.panel, className);

	function unassign(memberId: string, trackId: string) {
		if (onUnassign) onUnassign(memberId, trackId);
		else if (!associations) onAssign(memberId, "");
	}

	function inspectAt(memberId: string, trackId: string) {
		if (onInspectPair) {
			onInspectPair(memberId, trackId);
			return;
		}
		onInspectSource?.(memberId);
		onInspectPosition?.(trackId);
	}

	function scoreFor(memberId: string, trackId: string) {
		return matchingBoardSavedScore(savedScores, release, memberId, trackId);
	}

	return (
		<>
			<section
				data-matching-positions
				aria-labelledby={positionsTitleId}
				className={matchingBoardClasses(panelClass, "matching-board-positions")}
			>
				<h2 id={positionsTitleId} className={matchingBoardClass.heading}>
					{copy.positionsHeading(release.title)}
				</h2>
				<p className={matchingBoardClass.summary}>
					{release.tracklist_complete
						? copy.completeTrackList
						: copy.incompleteTrackList}{" "}
					· {copy.positionCount(positions.length)}
				</p>
				<p className={matchingBoardClass.instructions}>
					{copy.positionInstructions}
				</p>
				<ol className={matchingBoardClass.list}>
					{positions.map((position) => {
						const number =
							position.displayed_number || `${position.position + 1}`;
						const label = copy.positionLabel(
							position.medium + 1,
							number,
							position.title,
						);
						const occupants = occupantsFor(position.track_id);
						const automaticMembers =
							automaticByTrack.get(position.track_id) ?? [];
						const savedOnly = automaticMembers.filter(
							(memberId) => !occupants.includes(memberId),
						);
						const inspected = inspectedTrackId === position.track_id;
						const selectedAssignedHere =
							selection !== null && occupants.includes(selection);
						const selectedAvailable =
							selection !== null && selectedSource?.available !== false;
						const canAddSelected =
							Boolean(selection) &&
							selectedAvailable &&
							!selectedAssignedHere &&
							!disabled;
						const addLabel = !selection
							? copy.chooseSourceFirst
							: selectedAssignedHere
								? copy.alreadyAssignedHere(selectedSource?.label ?? "", label)
								: selectedSource
									? copy.assignSelectedTo(selectedSource.label, label)
									: copy.chooseSourceFirst;

						return (
							<li
								key={position.track_id}
								className={matchingBoardClasses(
									matchingBoardClass.listItem,
									matchingBoardClass.position,
								)}
								aria-label={label}
								data-inspected={inspected || undefined}
							>
								<MatchingDropZone
									groupId={groupId}
									trackId={position.track_id}
									trackName={label}
									dropHint={copy.dropHint}
									dropTargetLabel={copy.dropTarget(label)}
									disabled={disabled}
									onAssign={(fileId) => {
										onAssign(fileId, position.track_id);
										if (fileId === selection) setSelection(null);
										return true;
									}}
								>
									<div className={matchingBoardClass.positionHead}>
										{onInspectPosition ? (
											<button
												type="button"
												className={matchingBoardClasses(
													matchingBoardClass.positionTitle,
													matchingBoardClass.positionTitleButton,
													matchingBoardClass.focusRing,
												)}
												aria-pressed={inspected}
												aria-label={copy.inspectPosition(label)}
												title={position.title}
												onClick={() => onInspectPosition(position.track_id)}
											>
												<span className={matchingBoardClass.positionNumber}>
													{number}
												</span>
												<span className={matchingBoardClass.positionName}>
													{position.title}
												</span>
											</button>
										) : (
											<span
												className={matchingBoardClasses(
													matchingBoardClass.positionTitle,
													matchingBoardClass.positionTitleStatic,
												)}
											>
												<span className={matchingBoardClass.positionNumber}>
													{number}
												</span>
												<span className={matchingBoardClass.positionName}>
													{position.title}
												</span>
											</span>
										)}
										{mediaCount > 1 ? (
											<span className={matchingBoardClass.positionMedium}>
												{copy.disc(position.medium + 1)}
											</span>
										) : null}
										<button
											type="button"
											className={matchingBoardClasses(
												matchingBoardClass.addButton,
												matchingBoardClass.focusRing,
											)}
											disabled={!canAddSelected}
											aria-label={addLabel}
											title={addLabel}
											onClick={() => {
												if (!selection || !canAddSelected) return;
												onAssign(selection, position.track_id);
												setSelection(null);
											}}
										>
											{copy.addSelected}
										</button>
									</div>
									<div className={matchingBoardClass.assigned}>
										{occupants.map((memberId) => {
											const source = sourceFor(memberId);
											const confidence = scoreFor(memberId, position.track_id);
											const savedHere =
												automaticByMember[memberId] === position.track_id;
											return (
												<span
													key={memberId}
													className={matchingBoardClass.assignedFile}
												>
													<button
														type="button"
														className={matchingBoardClasses(
															matchingBoardClass.fileLabel,
															matchingBoardClass.fileLabelButton,
															matchingBoardClass.focusRing,
														)}
														title={source.path ?? source.label}
														aria-label={copy.inspectSource(source.label)}
														onClick={() =>
															inspectAt(memberId, position.track_id)
														}
													>
														{source.label}
													</button>
													{savedHere ? (
														<span className={matchingBoardClass.autoMarker}>
															{copy.savedAutomaticShort}
														</span>
													) : null}
													{confidence !== undefined ? (
														<span
															className={matchingBoardClass.score}
															title={copy.savedScoreLong(
																matchingBoardPercent(confidence),
															)}
														>
															{copy.savedScore(
																matchingBoardPercent(confidence),
															)}
														</span>
													) : null}
													<MatchingFileDragHandle
														groupId={groupId}
														fileId={memberId}
														name={source.label}
														available={!disabled && source.available !== false}
														label={copy.dragFile(source.label)}
													/>
													<button
														type="button"
														className={matchingBoardClasses(
															matchingBoardClass.removeButton,
															matchingBoardClass.focusRing,
														)}
														disabled={
															disabled || Boolean(associations && !onUnassign)
														}
														aria-label={copy.removeFile(source.label, label)}
														onClick={() =>
															unassign(memberId, position.track_id)
														}
													>
														×
													</button>
												</span>
											);
										})}
										{savedOnly.map((memberId) => {
											const source = sourceFor(memberId);
											const confidence = scoreFor(memberId, position.track_id);
											const content = (
												<>
													<span className={matchingBoardClass.autoMarker}>
														{copy.savedAutomatic}
													</span>
													<span className={matchingBoardClass.fileLabel}>
														{source.label}
													</span>
													{confidence !== undefined ? (
														<span
															className={matchingBoardClass.score}
															title={copy.savedScoreLong(
																matchingBoardPercent(confidence),
															)}
														>
															{copy.savedScore(
																matchingBoardPercent(confidence),
															)}
														</span>
													) : null}
												</>
											);
											return onInspectSource ||
												onInspectPosition ||
												onInspectPair ? (
												<button
													key={memberId}
													type="button"
													className={matchingBoardClasses(
														matchingBoardClass.savedFile,
														matchingBoardClass.savedFileButton,
														matchingBoardClass.focusRing,
													)}
													title={source.path ?? source.label}
													onClick={() => inspectAt(memberId, position.track_id)}
												>
													{content}
												</button>
											) : (
												<span
													key={memberId}
													className={matchingBoardClass.savedFile}
													title={source.path ?? source.label}
												>
													{content}
												</span>
											);
										})}
										{!occupants.length && !savedOnly.length ? (
											<span className={matchingBoardClass.empty}>
												{copy.noFilesAssigned}
											</span>
										) : null}
									</div>
									{positionTagOverrides?.[position.track_id] ? (
										<TrackTagOverrides
											{...positionTagOverrides[position.track_id]}
											locale={locale}
										/>
									) : null}
									{recordingSearch?.trackIds.includes(position.track_id) ? (
										<div className="mt-2 flex flex-wrap items-center gap-x-3 gap-y-2">
											<AppButton
												onPress={() =>
													recordingSearch.onOpen(position.track_id)
												}
											>
												{recordingSearch.label}
											</AppButton>
										</div>
									) : null}
								</MatchingDropZone>
							</li>
						);
					})}
				</ol>
			</section>

			<section
				data-matching-sources
				aria-labelledby={sourcesTitleId}
				className={matchingBoardClasses(panelClass, "matching-board-sources")}
			>
				<h2 id={sourcesTitleId} className={matchingBoardClass.heading}>
					{copy.sourcesHeading(freeMembers.length)}
				</h2>
				<p className={matchingBoardClass.instructions}>
					{copy.sourcesInstructions}
				</p>
				<MatchingSourceSortSelect
					locale={locale}
					value={activeSourceSort}
					onChange={setSourceSort}
					disabled={freeMembers.length < 2}
					hidden={hidden}
				/>
				<ul className={matchingBoardClass.list}>
					{freeMembersInOrder.map((memberId, index) => {
						const source = sourceFor(memberId);
						const selected = selection === memberId;
						const available = !disabled && source.available !== false;
						const sourceDescriptionId = `${sourcesTitleId}-${index}`;
						return (
							<li key={memberId} className={matchingBoardClass.listItem}>
								<div
									className={matchingBoardClasses(
										matchingBoardClass.source,
										"gap-y-0",
									)}
									data-selected={selected || undefined}
								>
									<button
										type="button"
										className={matchingBoardClasses(
											matchingBoardClass.sourceSelect,
											matchingBoardClass.focusRing,
										)}
										aria-pressed={selected}
										aria-label={copy.selectSource(source.label)}
										aria-describedby={sourceDescriptionId}
										disabled={!available}
										title={source.path ?? source.label}
										onClick={() => {
											if (selected) {
												setSelection(null);
												return;
											}
											setSelection(memberId);
											onInspectSource?.(memberId);
										}}
									>
										<MatchingBoardSourceLabel
											source={source}
											id={sourceDescriptionId}
										/>
										{source.available === false ? (
											<span className={matchingBoardClass.sourceMeta}>
												{copy.unavailable}
											</span>
										) : null}
									</button>
									<MatchingFileDragHandle
										groupId={groupId}
										fileId={memberId}
										name={source.label}
										available={available}
										label={copy.dragFile(source.label)}
									/>
									<MatchingBoardSourcePath source={source} locale={locale} />
								</div>
							</li>
						);
					})}
				</ul>
				{freeMembers.length === 0 ? (
					<p className={matchingBoardClass.empty}>{copy.allAssigned}</p>
				) : null}
				<p
					role="status"
					className={matchingBoardClasses(
						"matching-board-source-status",
						matchingBoardClass.sourceStatus,
					)}
				>
					{selectedSource
						? copy.selectedSource(selectedSource.label)
						: copy.selectSourceHint}
				</p>
			</section>
		</>
	);
}
