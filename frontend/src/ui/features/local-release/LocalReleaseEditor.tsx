import { useEffect, useRef, useState } from "react";
import { Button } from "react-aria-components";
import { LocalReleaseCancelDialog } from "./LocalReleaseCancelDialog";
import { LocalReleaseForm } from "./LocalReleaseForm";
import {
	LocalReleaseGenreCatalogContent,
	type LocalReleaseGenreCatalogModel,
} from "./LocalReleaseGenreCatalogOutlet";
import type {
	FindLocalArtists,
	LocalRecordingDraft,
	LocalReleaseArtist,
	LocalReleaseDraft,
	LocalReleaseRecording,
	SaveLocalArtist,
} from "./localReleaseFormModel";
import { localReleaseMessages } from "./localReleaseMessages";
import {
	Field,
	LookupStatus,
	muted,
	panel,
	primary,
	row,
	rows,
	secondary,
	useLookup,
} from "./localReleaseUi";
import {
	type LocalReleaseFormInitialValues,
	useLocalReleaseForm,
} from "./useLocalReleaseForm";

export type ReleaseCheckHit = {
	id: string;
	title: string;
	artist: string;
	provider: string;
	details?: string;
};

type EditionContinuation = {
	provider: string;
	load: (signal: AbortSignal) => Promise<readonly ReleaseCheckHit[]>;
};

function MoreEditions({
	locale,
	page,
}: {
	locale: "ru" | "en";
	page: EditionContinuation;
}) {
	const lookup = useLookup<ReleaseCheckHit>();
	const failed = lookup.result.kind === "error";
	const load = locale === "ru" ? "Загрузить ещё" : "Load more";
	const retry = locale === "ru" ? "Повторить загрузку" : "Retry loading";
	return (
		<>
			{failed && (
				<p role="alert">
					{page.provider} ·{" "}
					{locale === "ru"
						? "Не удалось загрузить следующую страницу."
						: "Could not load the next page."}
				</p>
			)}
			<Button
				className={`${secondary} w-fit`}
				isDisabled={lookup.result.kind === "pending"}
				onPress={() => void lookup.search(page.load)}
			>
				{failed ? retry : load} · {page.provider}
			</Button>
		</>
	);
}

export type LocalReleaseEditorProps = {
	locale: "ru" | "en";
	suggestedArtist: string;
	suggestedTitle: string;
	incomingLabel: string;
	groupDraft?: LocalReleaseFormInitialValues;
	retryGroup?: boolean;
	failedCatalogs?: readonly string[];
	checkedHits?: readonly ReleaseCheckHit[];
	moreEditions?: EditionContinuation;
	checkInvalid?: boolean;
	onResetCheck?: () => void;
	needsEditionCheck?: (draft: LocalReleaseDraft) => boolean;
	artists: readonly LocalReleaseArtist[];
	recordings: readonly LocalReleaseRecording[];
	checkRelease: (
		artist: string,
		title: string,
		signal?: AbortSignal,
	) => Promise<readonly ReleaseCheckHit[]>;
	findRecordings: (
		query: string,
		signal?: AbortSignal,
	) => Promise<readonly LocalReleaseRecording[]>;
	saveRecording: (
		data: LocalRecordingDraft,
	) => LocalReleaseRecording | Promise<LocalReleaseRecording>;
	findArtists: FindLocalArtists;
	saveArtist: SaveLocalArtist;
	/** Read only while the edit form is mounted. */
	useGenreCatalog: () => LocalReleaseGenreCatalogModel;
	onUseRelease: (id: string) => void;
	onSave: (data: LocalReleaseDraft) => void | Promise<void>;
	onCancel: () => void;
};

export function LocalReleaseEditor(props: LocalReleaseEditorProps) {
	const { locale, incomingLabel, onCancel } = props;
	const copy = localReleaseMessages[locale];
	const lookup = useLookup<ReleaseCheckHit>();
	const incomplete = Boolean(props.groupDraft && props.failedCatalogs?.length);
	const ready = lookup.result.kind === "ready";
	const hideResults =
		lookup.result.kind === "ready" &&
		(props.checkInvalid || (incomplete && !lookup.result.hits.length));
	const [step, setStep] = useState<"check" | "edit">(
		props.retryGroup ? "edit" : "check",
	);
	const [query, setQuery] = useState<{ artist: string; title: string }>();
	const [returningToCheck, setReturningToCheck] = useState(false);
	const [editionToUse, setEditionToUse] = useState<string>();
	const heading = useRef<HTMLHeadingElement>(null);
	const form = useLocalReleaseForm({
		fromGroup: Boolean(props.groupDraft),
		retryGroup: props.retryGroup,
		initialValues: {
			artist: props.suggestedArtist,
			title: props.suggestedTitle,
			...props.groupDraft,
		},
		onSave: (draft) => {
			if (!props.needsEditionCheck?.(draft)) return props.onSave(draft);
			const artist = draft.groupArtist ?? "";
			const title = draft.release_group_title;
			if (
				!query ||
				query.artist.trim() !== artist ||
				query.title.trim() !== title
			) {
				props.onResetCheck?.();
				lookup.reset();
			}
			setQuery({ artist, title });
			setStep("check");
		},
	});
	const search = query ?? form;
	useEffect(() => heading.current?.focus(), []);

	return (
		<>
			<section className="mx-auto grid w-full min-w-0 max-w-4xl gap-3 py-3 text-sm">
				<header className="min-w-0 border-b border-[var(--line)] pb-3">
					<p className={muted}>
						{copy.from} · {incomingLabel}
					</p>
					<h1
						ref={heading}
						tabIndex={-1}
						className="my-1 text-[26px]/[1.2] font-semibold tracking-[-.02em]"
					>
						{props.groupDraft ? copy.title : copy.standaloneTitle}
					</h1>
				</header>
				{step === "check" ? (
					<section
						className={`${panel} grid gap-3`}
						aria-labelledby="local-release-check"
					>
						<h2
							id="local-release-check"
							className="m-0 text-base font-semibold"
						>
							{copy.checkStep}
						</h2>
						<p className={muted}>{copy.checkHelp}</p>
						<form
							aria-label={copy.checkStep}
							className="grid items-end gap-2 sm:grid-cols-[minmax(0,1fr)_minmax(0,1fr)_auto]"
							onSubmit={(event) => {
								event.preventDefault();
								if (!search.title.trim() || lookup.result.kind === "pending")
									return;
								void lookup.search((signal) =>
									props.checkRelease(
										search.artist.trim(),
										search.title.trim(),
										signal,
									),
								);
							}}
						>
							<Field
								label={copy.artist}
								value={search.artist}
								onChange={(value) => {
									if (query) setQuery({ ...query, artist: value });
									else form.setArtist(value);
									props.onResetCheck?.();
									lookup.reset();
								}}
							/>
							<Field
								label={copy.release}
								value={search.title}
								required
								onChange={(value) => {
									if (query) setQuery({ ...query, title: value });
									else form.setTitle(value);
									props.onResetCheck?.();
									lookup.reset();
								}}
							/>
							<Button
								className={primary}
								type="submit"
								isDisabled={
									!search.title.trim() || lookup.result.kind === "pending"
								}
							>
								{copy.check}
							</Button>
						</form>
						{query && (
							<Button
								className={`${secondary} w-fit`}
								onPress={() => {
									if (lookup.result.kind === "pending") lookup.reset();
									setStep("edit");
								}}
							>
								{locale === "ru" ? "Вернуться к черновику" : "Return to draft"}
							</Button>
						)}
						{ready && incomplete && !props.checkInvalid && (
							<p role="alert">
								{locale === "ru"
									? "Повторите проверку каталогов"
									: "Retry the catalog check"}{" "}
								— {props.failedCatalogs?.join(", ")}
							</p>
						)}
						<LookupStatus
							result={hideResults ? { kind: "idle" } : lookup.result}
							copy={copy}
							empty={copy.noEditions}
						>
							{(hits) => (
								<>
									{hits.length > 0 && (
										<ul className={rows} aria-label={copy.editionResults}>
											{(props.checkedHits ?? hits).map((hit) => (
												<li className={row} key={hit.id}>
													<div className="min-w-0 wrap-anywhere">
														<strong>{hit.title}</strong>
														<p className={muted}>
															{[hit.artist, hit.provider, hit.details]
																.filter(Boolean)
																.join(" · ")}
														</p>
													</div>
													<Button
														className={secondary}
														onPress={() => {
															if (
																(query || returningToCheck) &&
																form.hasDraft()
															) {
																setEditionToUse(hit.id);
																form.setCancel(true);
															} else {
																props.onUseRelease(hit.id);
															}
														}}
													>
														{copy.useEdition}
													</Button>
												</li>
											))}
										</ul>
									)}
									{props.moreEditions && (
										<MoreEditions locale={locale} page={props.moreEditions} />
									)}
									{!query && !incomplete && (
										<Button
											className={`${primary} w-fit`}
											onPress={() => {
												if (props.groupDraft)
													setQuery({ artist: form.artist, title: form.title });
												setStep("edit");
											}}
										>
											{copy.next}
										</Button>
									)}
								</>
							)}
						</LookupStatus>
						<Button
							className={`${secondary} w-fit`}
							onPress={() => {
								if (form.hasDraft()) form.setCancel(true);
								else onCancel();
							}}
						>
							{copy.cancel}
						</Button>
					</section>
				) : (
					<LocalReleaseGenreCatalogContent useModel={props.useGenreCatalog}>
						<LocalReleaseForm
							locale={locale}
							form={form}
							heading={copy.editStep}
							titleReadOnly={!props.groupDraft}
							fromGroup={Boolean(props.groupDraft)}
							onRecheck={() => {
								if (props.groupDraft)
									setQuery(query ?? { artist: form.artist, title: form.title });
								else setReturningToCheck(true);
								setStep("check");
							}}
							suggestedArtist={props.suggestedArtist}
							artists={props.artists}
							recordings={props.recordings}
							findRecordings={props.findRecordings}
							saveRecording={props.saveRecording}
							findArtists={props.findArtists}
							saveArtist={props.saveArtist}
						/>
					</LocalReleaseGenreCatalogContent>
				)}
			</section>
			<LocalReleaseCancelDialog
				copy={copy}
				isOpen={form.cancel}
				onOpenChange={(open) => {
					if (!open) setEditionToUse(undefined);
					form.setCancel(open);
				}}
				onDiscard={() => {
					if (editionToUse) props.onUseRelease(editionToUse);
					else onCancel();
				}}
				savedRecordings={form.savedRecordings}
				savedArtists={form.savedArtists}
			/>
		</>
	);
}
