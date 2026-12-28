import {
	type ReactNode,
	useId,
	useLayoutEffect,
	useRef,
	useState,
} from "react";
import { AppButton } from "../../components/AppButton";
import { focusView } from "../../components/useViewFocus";
import type { MatchingScreenViewWorkspace } from "./MatchingScreenView";

function counts(board: NonNullable<MatchingScreenViewWorkspace["board"]>) {
	const active = new Set(
		board.sources
			.filter((file) => file.available !== false)
			.map((file) => file.id),
	);
	const assigned = new Set<string>();
	const occupied = new Set<string>();
	function count(file: string, track: string) {
		if (active.has(file)) {
			assigned.add(file);
			occupied.add(track);
		}
	}
	if (board.associations) {
		for (const [track, files] of Object.entries(board.associations))
			for (const file of files) count(file, track);
	} else {
		for (const [file, track] of Object.entries(board.assignments ?? {}))
			count(file, track);
	}
	const empty =
		board.release.positions?.filter((track) => !occupied.has(track.track_id))
			.length ?? 0;
	return { total: active.size, assigned: assigned.size, empty };
}

function CommitBar({ model }: { model: MatchingScreenViewWorkspace }) {
	const { board, footer, feedback, locale } = model;
	if (!board || !footer) return null;
	const { total, assigned, empty } = counts(board);
	const ru = locale === "ru";
	return (
		<footer className="matching-commit flex shrink-0 items-center justify-between gap-2 border-t border-[var(--line)] pt-2">
			<div
				title={footer.summary}
				className="flex flex-wrap gap-x-5 text-sm tabular-nums max-[700px]:block max-[700px]:text-xs"
			>
				<strong className="block font-semibold">
					{ru ? "Назначено" : "Assigned"} {assigned}/{total}
				</strong>
				<span className="block">
					{ru ? "Свободно" : "Free"} {total - assigned}
				</span>
				<span className="block">
					{ru ? "Пустых треков" : "Empty tracks"} {empty}
				</span>
			</div>
			<span
				data-matching-feedback
				role="status"
				className={
					feedback?.visible
						? "min-w-0 flex-1 truncate text-sm text-[var(--muted)] max-[1000px]:sr-only"
						: "sr-only"
				}
			>
				{feedback?.text}
			</span>
			<AppButton
				variant="primary"
				aria-label={footer.previewLabel}
				isDisabled={footer.previewDisabled}
				onPress={footer.onPreview}
			>
				<span className="max-[520px]:hidden">{footer.previewLabel}</span>
				<span className="min-[520px]:hidden">
					{ru ? "Предпросмотр" : "Preview"}
				</span>
			</AppButton>
		</footer>
	);
}

type PairReview = NonNullable<MatchingScreenViewWorkspace["pairReview"]>;
type ReviewPair = PairReview["pairs"][number];

function PairNavigator({
	review,
	board,
	ru,
	jump,
}: {
	review: PairReview;
	board: NonNullable<MatchingScreenViewWorkspace["board"]>;
	ru: boolean;
	jump: (pair: ReviewPair) => void;
}) {
	const { reason, pairs, threshold } = review;
	const dialog = useRef<HTMLDialogElement>(null);
	const title = useId();
	const current = pairs.findIndex(
		(pair) =>
			pair.sourceId === board.selectedSourceId &&
			pair.trackId === board.inspectedTrackId,
	);
	const next = pairs[current + 1] ?? pairs[0];
	const heading = reason ?? (ru ? "Ниже порога" : "Below threshold");
	const limit = ru ? "Порог" : "Threshold";
	const action =
		current >= 0 && pairs.length > 1
			? ru
				? "Следующая"
				: "Next"
			: ru
				? "К паре"
				: "Go to pair";
	return (
		<div className="flex min-w-0 shrink-0 items-center gap-2 text-sm">
			<span
				className="min-w-0 truncate font-medium text-[var(--warning)]"
				title={heading}
			>
				{heading}
			</span>
			{next && (
				<AppButton
					size="sm"
					className="shrink-0 pointer-coarse:min-h-11"
					isDisabled={board.disabled}
					aria-label={`${action} · ${next.file} → ${next.position} · ${next.score}% · ${limit} ${threshold}%`}
					onPress={() => jump(next)}
				>
					{action}
					<span className="hidden max-w-48 truncate min-[900px]:inline">
						{next.position}
					</span>
					<span className="hidden tabular-nums min-[560px]:inline">
						{next.score}% · {limit} {threshold}%
					</span>
				</AppButton>
			)}
			<AppButton
				variant="ghost"
				size="sm"
				className="shrink-0 pointer-coarse:min-h-11"
				aria-haspopup="dialog"
				onPress={() => dialog.current?.showModal()}
			>
				{ru ? "Детали" : "Details"}
				{pairs.length ? ` (${pairs.length})` : ""}
			</AppButton>
			<dialog
				ref={dialog}
				aria-labelledby={title}
				className="m-auto max-h-[85dvh] w-[min(34rem,calc(100vw-2rem))] overflow-auto overscroll-contain rounded-xl border border-[var(--line)] bg-[var(--surface)] p-4 text-[var(--ink)] shadow-xl backdrop:bg-black/40"
			>
				<div className="flex items-center justify-between gap-2">
					<h2 id={title} className="font-semibold">
						{heading}
					</h2>
					<AppButton
						size="sm"
						className="pointer-coarse:min-h-11"
						onPress={() => dialog.current?.close()}
					>
						{ru ? "Закрыть" : "Close"}
					</AppButton>
				</div>
				{reason && (
					<>
						<p className="mt-3">{review.explanation}</p>
						<p className="mt-2">
							{ru
								? "Прежнее назначение, опубликованный файл и теги сохранены."
								: "The previous assignment, published file and tags are unchanged."}
						</p>
						<p className="mt-1 text-[var(--muted)]">
							{ru
								? "Проверьте соответствие или выберите другое издание."
								: "Review the match or choose another edition."}
						</p>
					</>
				)}
				{!pairs.length && (
					<p className="mt-3 font-medium">
						{limit} {threshold}%
					</p>
				)}
				{pairs.length > 0 && (
					<>
						<p className="mt-3 mb-2 text-[var(--muted)]">
							{ru
								? "Пары ниже порога можно назначить вручную. Выберите пару для сравнения."
								: "Pairs below the threshold can be assigned manually. Select a pair to compare."}
						</p>
						<ul className="divide-y divide-[var(--line)]">
							{pairs.map((pair) => (
								<li key={JSON.stringify([pair.sourceId, pair.trackId])}>
									<button
										type="button"
										disabled={board.disabled}
										className="flex min-h-11 w-full cursor-pointer items-center justify-between gap-2 rounded-md p-2 text-left hover:bg-[var(--raised)] focus-visible:outline-2 focus-visible:outline-[var(--accent)]"
										onClick={() => {
											dialog.current?.close();
											jump(pair);
										}}
									>
										<span className="min-w-0 wrap-anywhere">
											{pair.file}
											<span className="block text-[var(--muted)]">
												→ {pair.position}
											</span>
										</span>
										<span className="shrink-0 font-medium text-[var(--warning)] tabular-nums">
											{pair.score}%
											<span className="block text-xs text-[var(--muted)]">
												{limit} {threshold}%
											</span>
										</span>
									</button>
								</li>
							))}
						</ul>
					</>
				)}
			</dialog>
		</div>
	);
}

const heights = [
	"h-1/5",
	"h-1/4",
	"h-[30%]",
	"h-[35%]",
	"h-2/5",
	"h-[45%]",
	"h-1/2",
	"h-[55%]",
	"h-3/5",
	"h-[65%]",
];
const clamp = (height: number) =>
	Math.max(20, Math.min(65, Math.round(height / 5) * 5));

export function MatchingWorkspaceLayout({
	model,
	children,
	details,
	searching,
}: {
	model: MatchingScreenViewWorkspace;
	children: ReactNode;
	details: ReactNode;
	searching: boolean;
}) {
	const [files, setFiles] = useState(true);
	const [collapsed, collapse] = useState(false);
	const [height, resize] = useState(40);
	const area = useRef<HTMLDivElement>(null);
	const id = useId();
	const ru = model.locale === "ru";
	const title = ru ? "Сведения о файле" : "File details";
	const [jumpTarget, setJumpTarget] = useState<ReviewPair>();
	useLayoutEffect(() => {
		if (!jumpTarget) return;
		setJumpTarget(undefined);
		const scroll = { block: "nearest" } as const;
		area.current
			?.querySelector<HTMLElement>("[data-matching-sources] [data-selected]")
			?.scrollIntoView?.(scroll);
		focusView(
			area.current?.querySelector<HTMLElement>(
				"[data-matching-positions] [data-inspected] [data-position-select]",
			),
			{ preventScroll: true, scroll },
		);
	}, [jumpTarget]);
	return (
		<div data-matching-workspace className="flex h-full min-h-0 flex-col gap-2">
			{model.pairReview &&
				model.board &&
				!model.hidden &&
				!model.preview &&
				!searching && (
					<PairNavigator
						review={model.pairReview}
						board={model.board}
						ru={ru}
						jump={(pair) => {
							model.board?.onInspectPair?.(pair.sourceId, pair.trackId);
							setFiles(false);
							collapse(false);
							setJumpTarget(pair);
						}}
					/>
				)}
			<div className="flex gap-2 min-[900px]:hidden">
				<AppButton
					size="sm"
					aria-pressed={files}
					variant={files ? "primary" : "secondary"}
					onPress={() => setFiles(true)}
				>
					{ru ? "Файлы" : "Files"}
				</AppButton>
				<AppButton
					size="sm"
					aria-pressed={!files}
					variant={files ? "secondary" : "primary"}
					onPress={() => setFiles(false)}
				>
					{searching ? (ru ? "Поиск" : "Search") : ru ? "Треки" : "Tracks"}
				</AppButton>
			</div>
			<div className="flex min-h-0 flex-1 flex-col" ref={area}>
				<div
					className={`grid min-h-0 flex-1 grid-rows-[minmax(0,1fr)] gap-3 min-[900px]:grid-cols-[minmax(0,2fr)_minmax(0,3fr)] ${files ? "max-[900px]:[&>[data-matching-positions]]:hidden max-[900px]:[&>[data-edition-search]]:hidden" : "max-[900px]:[&>[data-matching-sources]]:hidden"}`}
				>
					{children}
				</div>
				{details && (
					<>
						<div className="flex h-8 shrink-0 items-center gap-3">
							<button
								type="button"
								className="cursor-pointer rounded text-sm font-medium hover:underline focus-visible:outline-2 focus-visible:outline-[var(--accent)]"
								aria-controls={id}
								aria-expanded={!collapsed}
								onClick={() => collapse(!collapsed)}
							>
								<span aria-hidden>{collapsed ? "▸ " : "▾ "}</span>
								{title}
							</button>
							{!collapsed && (
								<hr
									aria-orientation="horizontal"
									aria-controls={id}
									aria-label={
										ru ? "Высота сведений о файле" : "File details height"
									}
									aria-valuemin={20}
									aria-valuemax={65}
									aria-valuenow={height}
									tabIndex={0}
									className="m-0 flex h-6 flex-1 touch-none cursor-row-resize items-center justify-center rounded border-0 focus-visible:outline-2 focus-visible:outline-[var(--accent)] before:h-1 before:w-12 before:rounded-full before:bg-[var(--control)] hover:before:bg-[var(--accent)]"
									onPointerDown={(event) =>
										event.currentTarget.setPointerCapture(event.pointerId)
									}
									onPointerMove={(event) => {
										if (!event.currentTarget.hasPointerCapture(event.pointerId))
											return;
										const rect = area.current?.getBoundingClientRect();
										if (rect?.height)
											resize(
												clamp(
													(100 * (rect.bottom - event.clientY - 16)) /
														rect.height,
												),
											);
									}}
									onKeyDown={(event) => {
										const step = {
											ArrowUp: 5,
											ArrowDown: -5,
											Home: -100,
											End: 100,
										}[event.key];
										if (step) {
											event.preventDefault();
											resize(clamp(height + step));
										}
									}}
								/>
							)}
						</div>
						<section
							id={id}
							data-matching-inspector
							aria-label={title}
							hidden={collapsed}
							className={`${heights[(height - 20) / 5]} min-h-0 shrink-0 overflow-hidden rounded-lg border border-[var(--line)] bg-[var(--surface)]`}
						>
							{details}
						</section>
					</>
				)}
			</div>
			{!searching && <CommitBar model={model} />}
		</div>
	);
}
