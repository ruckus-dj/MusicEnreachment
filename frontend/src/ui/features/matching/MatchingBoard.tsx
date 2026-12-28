import { type ReactNode, useId, useMemo, useState } from "react";
import {
	type MatchingBoardSource,
	MatchingBoardSourceLabel,
} from "./MatchingBoardSourceLabel";
import { MatchingBoardTrack, matchingDuration } from "./MatchingBoardTrack";
import { MatchingFileDragHandle } from "./MatchingDnD";
import { MatchingSourceSortSelect } from "./MatchingSourceSortSelect";
import { matchingBoardMessages } from "./matchingBoardMessages";
import {
	matchingBoardClass,
	matchingBoardClasses,
} from "./matchingBoardStyles";
import {
	matchingBoardAutomaticForRelease,
	matchingBoardSavedScore,
} from "./scoring";
import {
	compareSourceFiles,
	type SourceFileSort,
	sourceOrderKey,
} from "./sourceFileOrder";
import type { TrackTagOverridesProps } from "./TrackTagOverrides";
import type {
	MatchingWorkspaceAutomaticAssignments,
	MatchingWorkspaceLocale,
	MatchingWorkspacePosition,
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
	/** Authoritative additive associations, track id to member ids. */
	associations?: Readonly<Record<string, readonly string[]>> | null;
	automaticAssignments?: MatchingWorkspaceAutomaticAssignments | null;
	savedScores?: MatchingWorkspaceSavedScores | null;
	disabled?: boolean;
	/** Close transient board popups while the host keeps the board mounted hidden. */
	hidden?: boolean;
	/** Leave the right grid slot to the host's edition search. */
	positionsHidden?: boolean;
	/** Replace the tracklist pane's header without replacing its actions. */
	editionHeader?: ReactNode;
	inspectedTrackId?: string;
	pairScore?: string;
	selectedSourceId?: string | null;
	defaultSelectedSourceId?: string | null;
	sourceSort?: SourceFileSort;
	defaultSourceSort?: SourceFileSort;
	onSourceSortChange?: (sort: SourceFileSort) => void;
	/** Explicit locale; the portable module never reads an app i18n provider. */
	locale: MatchingWorkspaceLocale;
	onSelectedSourceChange?: (memberId: string | null) => void;
	onAssign: (memberId: string, trackId: string) => void;
	onUnassign?: (memberId: string, trackId: string) => void;
	onInspectPosition?: (trackId: string) => void;
	onInspectSource?: (memberId: string) => void;
	/** Supersedes separate inspection callbacks when both endpoints are known. */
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

function trackNumber(position: MatchingWorkspacePosition) {
	return position.displayed_number || String(position.position + 1);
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
	positionsHidden,
	editionHeader,
	inspectedTrackId,
	pairScore,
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
	const ru = locale === "ru";
	const baseId = useId();
	const sourcesTitleId = `${baseId}-sources`;
	const positionsTitleId = `${baseId}-positions`;
	const [uncontrolledSource, setUncontrolledSource] = useState(
		defaultSelectedSourceId ?? null,
	);
	const [uncontrolledSort, setUncontrolledSort] = useState<SourceFileSort>(
		defaultSourceSort ?? "track",
	);
	const [positionChoice, setPositionChoice] = useState<{
		groupId: string;
		releaseId: string;
		trackId: string;
	}>();
	const [draggedSourceId, setDraggedSourceId] = useState<string | null>(null);
	const collator = useMemo(
		() => new Intl.Collator(locale, { numeric: true, sensitivity: "base" }),
		[locale],
	);
	const selection =
		selectedSourceId === undefined ? uncontrolledSource : selectedSourceId;
	const activeSourceSort = sourceSort ?? uncontrolledSort;
	const sourceById = new Map(sources.map((source) => [source.id, source]));
	const positions = [...(release.positions ?? [])].sort(
		(left, right) =>
			left.medium - right.medium || left.position - right.position,
	);
	const automaticByMember = matchingBoardAutomaticForRelease(
		automaticAssignments,
		release,
	);
	const multipleMedia =
		new Set(positions.map((position) => position.medium)).size > 1;
	const membersByTrack = new Map<string, string[]>();
	const automaticByTrack = new Map<string, string[]>();
	for (const memberId of members) {
		const assigned = assignments?.[memberId];
		if (!associations && assigned) append(membersByTrack, assigned, memberId);
		const automatic = automaticByMember[memberId];
		if (automatic) append(automaticByTrack, automatic, memberId);
	}
	const tracks = positions.map((position) => {
		const id = position.track_id;
		const number = trackNumber(position);
		return {
			position,
			number,
			label: copy.positionLabel(position.medium + 1, number, position.title),
			shortLabel: `${multipleMedia ? `${copy.disc(position.medium + 1)} / ` : ""}${number} ${position.title}`,
			occupants: associations?.[id] ?? membersByTrack.get(id) ?? [],
		};
	});
	const assignedBySource = new Map<string, string[]>();
	for (const track of tracks) {
		for (const memberId of track.occupants) {
			append(assignedBySource, memberId, track.shortLabel);
		}
	}
	const orderedSources = members
		.map((id) => {
			const source = sourceFor(id);
			return { source, order: sourceOrderKey(source) };
		})
		.sort((left, right) =>
			compareSourceFiles(left.order, right.order, activeSourceSort, collator),
		);
	const selectedSource =
		selection && members.includes(selection) ? sourceFor(selection) : undefined;
	const selectedTrackId =
		inspectedTrackId ??
		(positionChoice?.groupId === groupId &&
		positionChoice.releaseId === release.release_id
			? positionChoice.trackId
			: undefined);
	const selectedTrack = tracks.find(
		({ position }) => position.track_id === selectedTrackId,
	);
	const draggedSource = draggedSourceId
		? sourceById.get(draggedSourceId)
		: undefined;
	const panelClass = matchingBoardClasses(
		matchingBoardClass.workspacePanel,
		className,
	);

	function sourceFor(id: string): MatchingBoardSource {
		return sourceById.get(id) ?? { id, label: id };
	}

	function setSelection(next: string | null) {
		if (selectedSourceId === undefined) setUncontrolledSource(next);
		onSelectedSourceChange?.(next);
	}

	function setPosition(trackId: string) {
		setPositionChoice({ groupId, releaseId: release.release_id, trackId });
	}

	function inspectPair(memberId: string, trackId: string) {
		if (onInspectPair) onInspectPair(memberId, trackId);
		else {
			onInspectSource?.(memberId);
			onInspectPosition?.(trackId);
		}
	}

	function choosePair(memberId: string, trackId: string) {
		setSelection(memberId);
		setPosition(trackId);
		inspectPair(memberId, trackId);
	}

	function assign(memberId: string, track: (typeof tracks)[number]) {
		if (
			disabled ||
			positionsHidden ||
			!members.includes(memberId) ||
			sourceFor(memberId).available === false
		)
			return;
		const trackId = track.position.track_id;
		if (!track.occupants.includes(memberId)) onAssign(memberId, trackId);
		// The host may clear its controlled selection as part of the assignment.
		// Restore both endpoints after the mutation, including a drop on an existing pair.
		choosePair(memberId, trackId);
	}

	const alreadyAssigned = Boolean(
		selectedSource && selectedTrack?.occupants.includes(selectedSource.id),
	);
	const canAssign = Boolean(
		selectedTrack &&
			selectedSource &&
			selectedSource.available !== false &&
			!alreadyAssigned &&
			!disabled,
	);

	return (
		<>
			<section
				data-matching-sources
				aria-labelledby={sourcesTitleId}
				className={matchingBoardClasses(panelClass, "matching-board-sources")}
			>
				<div className={matchingBoardClass.workspaceHeader}>
					<h2 id={sourcesTitleId} className="m-0 text-sm font-semibold">
						{ru ? "Файлы" : "Files"}{" "}
						<span className={matchingBoardClass.workspaceTime}>
							{members.length}
						</span>
					</h2>
					<MatchingSourceSortSelect
						locale={locale}
						value={activeSourceSort}
						onChange={(sort) => {
							if (sourceSort === undefined) setUncontrolledSort(sort);
							onSourceSortChange?.(sort);
						}}
						disabled={members.length < 2}
						hidden={hidden}
					/>
				</div>
				<ul className={matchingBoardClass.workspaceScroll}>
					{orderedSources.map(({ source, order }) => {
						const selected = selection === source.id;
						const linked = assignedBySource.get(source.id);
						const albumDate = [source.music?.album, source.music?.date]
							.filter(Boolean)
							.join(" · ");
						const assignment =
							linked?.join("; ") ?? (ru ? "Не назначен" : "Unassigned");
						const status =
							source.available === false
								? `${copy.unavailable} · ${assignment}`
								: assignment;
						const number =
							order.trackNumber == null
								? "—"
								: [order.discNumber, order.trackNumber]
										.filter(Boolean)
										.join(".");
						return (
							<li
								key={source.id}
								data-selected={selected || undefined}
								className={matchingBoardClasses(
									matchingBoardClass.workspaceRow,
									matchingBoardClass.workspaceSource,
								)}
							>
								<button
									type="button"
									className={matchingBoardClasses(
										matchingBoardClass.workspaceSourceSelect,
										matchingBoardClass.focusRing,
									)}
									aria-pressed={selected}
									aria-label={copy.selectSource(source.label)}
									aria-describedby={`${baseId}-source-${source.id}`}
									title={source.path ?? source.label}
									onClick={() => {
										if (selected) {
											setSelection(null);
										} else if (selectedTrack && !positionsHidden) {
											choosePair(source.id, selectedTrack.position.track_id);
										} else {
											setSelection(source.id);
											onInspectSource?.(source.id);
										}
									}}
								>
									<span className={matchingBoardClass.workspaceNumber}>
										{number}
									</span>
									<MatchingBoardSourceLabel source={source} compact />
									<span className={matchingBoardClass.workspaceTime}>
										{matchingDuration(source.durationMs)}
									</span>
									<span className={matchingBoardClass.workspaceAssignment}>
										{albumDate ? (
											<span
												className="max-w-1/2 shrink-0 truncate"
												title={albumDate}
											>
												{albumDate}
											</span>
										) : null}
										<span
											id={`${baseId}-source-${source.id}`}
											className="min-w-0 truncate"
											title={status}
										>
											{linked ? `${ru ? "Назначен" : "Assigned"} · ` : ""}
											{status}
										</span>
									</span>
								</button>
								<MatchingFileDragHandle
									groupId={groupId}
									fileId={source.id}
									name={source.label}
									available={
										!disabled && !positionsHidden && source.available !== false
									}
									label={copy.dragFile(source.label)}
									onDragChange={setDraggedSourceId}
								/>
							</li>
						);
					})}
					{orderedSources.length === 0 ? (
						<li className="px-3 py-2 text-sm text-[var(--muted)]">
							{ru ? "Нет файлов" : "No files"}
						</li>
					) : null}
				</ul>
			</section>

			{positionsHidden ? null : (
				<section
					data-matching-positions
					aria-labelledby={positionsTitleId}
					className={matchingBoardClasses(
						panelClass,
						"matching-board-positions",
					)}
				>
					<div className={matchingBoardClass.workspaceHeader}>
						{editionHeader != null ? (
							<div className="w-full min-w-0">{editionHeader}</div>
						) : (
							<>
								<span className="text-sm font-semibold">
									{ru ? "Треклист" : "Tracklist"}
								</span>
								<span className={matchingBoardClass.sourceMeta}>
									{release.tracklist_complete === false
										? copy.incompleteTrackList
										: copy.positionCount(tracks.length)}
								</span>
							</>
						)}
						<h2 id={positionsTitleId} className="sr-only">
							{copy.positionsHeading(release.title)}
						</h2>
					</div>
					<ol className={matchingBoardClass.workspaceScroll}>
						{tracks.map((track) => {
							const { position, number, label, occupants } = track;
							const trackId = position.track_id;
							return (
								<MatchingBoardTrack
									key={trackId}
									locale={locale}
									groupId={groupId}
									position={position}
									number={number}
									label={label}
									multipleMedia={multipleMedia}
									selected={selectedTrackId === trackId}
									selectedSourceId={selection}
									occupants={occupants.map((id) => sourceFor(id))}
									automatic={(automaticByTrack.get(trackId) ?? []).map(
										sourceFor,
									)}
									scoreFor={(id) =>
										matchingBoardSavedScore(savedScores, release, id, trackId)
									}
									disabled={disabled}
									draggedDurationMs={draggedSource?.durationMs}
									tagOverrides={positionTagOverrides?.[trackId]}
									recordingSearch={
										recordingSearch?.trackIds.includes(trackId)
											? recordingSearch
											: undefined
									}
									onSelect={() => {
										if (selectedSource) {
											choosePair(selectedSource.id, trackId);
										} else {
											setPosition(trackId);
											onInspectPosition?.(trackId);
										}
									}}
									onSelectPair={(id) => choosePair(id, trackId)}
									onAssign={(id) => assign(id, track)}
									onDragChange={setDraggedSourceId}
									onRemove={
										disabled || (associations && !onUnassign)
											? undefined
											: (id) => {
													if (onUnassign) onUnassign(id, trackId);
													else onAssign(id, "");
												}
									}
								/>
							);
						})}
						{tracks.length === 0 ? (
							<li className="px-3 py-2 text-sm text-[var(--muted)]">
								{ru ? "Нет позиций" : "No positions"}
							</li>
						) : null}
					</ol>
					<div className={matchingBoardClass.workspaceFooter}>
						<div role="status" className="min-w-0">
							{selectedSource && selectedTrack ? (
								<>
									<div
										className="truncate text-xs font-medium"
										title={selectedSource.label}
									>
										{selectedSource.music?.title || selectedSource.label}
									</div>
									<div
										className={matchingBoardClass.sourceMeta}
										title={selectedTrack.shortLabel}
									>
										{alreadyAssigned
											? `${ru ? "Назначен" : "Assigned"} · `
											: ""}
										{selectedTrack.shortLabel}
									</div>
									{pairScore && (
										<div className="text-xs font-medium text-[var(--warning)] tabular-nums">
											{pairScore}
										</div>
									)}
								</>
							) : (
								<div className="text-xs text-[var(--muted)]">
									{selectedSource
										? ru
											? "Выберите позицию"
											: "Select a position"
										: selectedTrack
											? ru
												? "Выберите файл"
												: "Select a file"
											: ru
												? "Выберите файл и позицию"
												: "Select a file and a position"}
								</div>
							)}
						</div>
						<button
							type="button"
							className={matchingBoardClasses(
								"min-h-9 shrink-0 rounded-[var(--control-radius)] border border-transparent bg-[var(--button)] px-3 text-sm font-medium text-[var(--button-text)] enabled:cursor-pointer enabled:hover:bg-[var(--button-hover)] disabled:border-[var(--line)] disabled:bg-[var(--raised)] disabled:text-[var(--muted)]",
								matchingBoardClass.focusRing,
							)}
							disabled={!canAssign}
							aria-label={
								selectedSource && selectedTrack
									? copy.assignSelectedTo(
											selectedSource.label,
											selectedTrack.label,
										)
									: undefined
							}
							onClick={() => {
								if (selectedSource && selectedTrack)
									assign(selectedSource.id, selectedTrack);
							}}
						>
							{copy.addSelected}
						</button>
					</div>
				</section>
			)}
		</>
	);
}

function append(map: Map<string, string[]>, key: string, value: string) {
	const values = map.get(key);
	if (values) values.push(value);
	else map.set(key, [value]);
}
