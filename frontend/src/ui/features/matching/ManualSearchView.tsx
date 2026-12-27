import { useId } from "react";
import { Button as AriaButton, type ButtonProps } from "react-aria-components";
import { AppButton } from "../../components/AppButton";
import {
	type ManualSearchMessageKey,
	type ManualSearchSelection,
	type ManualSearchViewItem,
	type ManualSearchViewProps,
	manualSearchMessage,
} from "./manualSearchContract";

function Button({ className, ...props }: ButtonProps) {
	return (
		<AriaButton
			{...props}
			className={`inline-flex h-9 cursor-pointer items-center justify-center gap-1.5 rounded-lg border border-[var(--line)] bg-[var(--surface)] px-3 text-sm font-medium text-[var(--ink)] hover:border-[var(--control)] hover:bg-[var(--raised)] active:bg-[var(--raised)] disabled:cursor-not-allowed disabled:border-[var(--line)] disabled:bg-[var(--raised)] disabled:text-[var(--muted)] focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:outline-offset-0 pointer-coarse:h-10 ${className ?? ""}`}
		/>
	);
}

function editionDetails(
	item: ManualSearchViewItem,
	message: (
		key: ManualSearchMessageKey,
		values?: Record<string, string | number>,
	) => string,
) {
	const formats = item.formats.join(" / ");
	const labels = item.labels.flatMap(({ name, catalogNumber }) =>
		name ? [catalogNumber ? `${name} (${catalogNumber})` : name] : [],
	);
	const unpairedNumbers = item.labels.flatMap(({ name, catalogNumber }) =>
		!name && catalogNumber ? [catalogNumber] : [],
	);
	return [
		item.releaseGroupTitle
			? message("releaseGroup", { title: item.releaseGroupTitle })
			: undefined,
		item.date ? message("releaseDate", { date: item.date }) : undefined,
		item.country
			? message("releaseCountry", { country: item.country })
			: undefined,
		item.trackCount !== undefined
			? message("releaseTracks", { count: item.trackCount })
			: undefined,
		formats ? message("releaseFormats", { formats }) : undefined,
		item.mediaCount > 1
			? message("discCount", { count: item.mediaCount })
			: undefined,
		labels.length
			? message("releaseLabels", { labels: labels.join(", ") })
			: undefined,
		unpairedNumbers.length
			? message("catalogNumbers", { numbers: unpairedNumbers.join(", ") })
			: undefined,
		item.score !== undefined
			? message("score", { score: item.score })
			: undefined,
	].filter((detail): detail is string => Boolean(detail));
}

function chooseLabel(
	item: ManualSearchViewItem,
	selected: boolean,
	providerName: string | undefined,
	message: (
		key: ManualSearchMessageKey,
		values?: Record<string, string | number>,
	) => string,
) {
	const details = [
		providerName,
		item.disambiguation,
		item.artistCredit
			? message("releaseArtist", { artist: item.artistCredit })
			: undefined,
		...editionDetails(item, message),
	]
		.filter(Boolean)
		.join(", ");
	return details
		? message(
				selected ? "selectedReleaseDescribed" : "selectReleaseDescribed",
				{ title: item.title, details },
			)
		: message(selected ? "selectedReleaseTitled" : "selectReleaseTitled", {
				title: item.title,
			});
}

function normalizedSelection(value: ManualSearchSelection | null | undefined) {
	if (!value) return undefined;
	const { provider } = value;
	const id = typeof value.id === "string" ? value.id.trim() : "";
	if (!id || !provider) return undefined;
	return { provider, id };
}

function isItemSelected(
	item: ManualSearchViewItem,
	selection: ManualSearchSelection | undefined,
) {
	return (
		selection !== undefined &&
		item.provider === selection.provider &&
		item.id === selection.id
	);
}

function pageLimitValue(limit: string) {
	const value = Number(limit);
	return Number.isInteger(value) && value >= 1 && value <= 100 ? value : 0;
}

export function ManualSearchView({
	locale,
	variant = "editions",
	compact = false,
	actions,
	catalogs,
	catalogName = (code) => code,
	catalog,
	onCatalogChange,
	query,
	limit,
	offset,
	disabled = false,
	pending = false,
	results,
	errors = [],
	selectedItem,
	onQueryChange,
	onLimitChange,
	onSearch,
	onSelectItem,
	onPrevious,
	onNext,
}: ManualSearchViewProps) {
	const id = useId();
	const message = (
		key: ManualSearchMessageKey,
		values?: Record<string, string | number>,
	) => manualSearchMessage(locale, key, values);
	const pageLimit = pageLimitValue(limit);
	const canSearch = Boolean(
		query.trim() &&
			pageLimit &&
			!pending &&
			!disabled &&
			catalogs?.length !== 0,
	);
	const showProviders = variant === "editions";
	const selection = normalizedSelection(selectedItem);
	const safeOffset = Number.isSafeInteger(offset) && offset >= 0 ? offset : 0;
	const searchTitle = message(
		showProviders ? "searchTitleEditions" : "searchTitle",
	);
	const queryLabel = message(
		compact
			? showProviders
				? "searchScopeEditions"
				: "searchTitle"
			: "searchQuery",
	);
	const limitField = (
		<>
			<label className="sr-only" htmlFor={`${id}-limit`}>
				{message("resultLimit")}
			</label>
			<input
				id={`${id}-limit`}
				type="number"
				min="1"
				max="100"
				step="1"
				aria-invalid={!pageLimit || undefined}
				aria-describedby={
					compact && !pageLimit ? `${id}-limit-hint` : undefined
				}
				className="h-9 w-24 rounded-lg border border-[var(--line)] bg-[var(--surface)] px-3 text-sm text-[var(--ink)] hover:border-[var(--control)] focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:outline-offset-0 max-[600px]:h-10"
				value={limit}
				disabled={pending || disabled}
				onChange={(event) => onLimitChange(event.target.value)}
			/>
		</>
	);

	return (
		<section
			className="grid min-w-0 content-start gap-2"
			aria-label={compact ? searchTitle : undefined}
			aria-labelledby={compact ? undefined : `${id}-title`}
		>
			{compact ? null : (
				<>
					<h2 id={`${id}-title`} className="m-0 text-sm font-semibold">
						{searchTitle}
					</h2>
					<p className="m-0 text-sm text-[var(--muted)]">
						{message(
							showProviders ? "searchDescriptionEditions" : "searchDescription",
						)}
					</p>
				</>
			)}
			<form
				className={compact ? "grid min-w-0 gap-2" : "mt-3 grid gap-2"}
				onSubmit={(event) => {
					event.preventDefault();
					if (canSearch) onSearch();
				}}
			>
				{catalogs && onCatalogChange && (
					<select
						aria-label={message("catalog")}
						className="h-9 w-full min-w-0 rounded-lg border border-[var(--line)] bg-[var(--surface)] px-2 text-sm focus-visible:outline-2 focus-visible:outline-[var(--accent)] pointer-coarse:h-11"
						disabled={pending || disabled}
						value={catalog}
						onChange={(event) => onCatalogChange(event.target.value)}
					>
						<option value="">
							{message(catalogs.length ? "all" : "none")}
						</option>
						{catalogs.map((code) => (
							<option key={code} value={code}>
								{catalogName(code)}
							</option>
						))}
					</select>
				)}
				<label
					className={compact ? "text-sm font-medium" : "sr-only"}
					htmlFor={`${id}-query`}
				>
					{queryLabel}
				</label>
				<div className="flex min-w-0 flex-wrap items-stretch gap-2">
					<input
						id={`${id}-query`}
						dir="auto"
						placeholder={compact ? message("searchPlaceholder") : undefined}
						className="min-h-9 min-w-0 flex-1 rounded-lg border border-[var(--control)] bg-[var(--surface)] px-3 text-sm text-[var(--ink)] placeholder:text-[var(--muted)] hover:border-[var(--ink)] focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:outline-offset-0 max-[600px]:text-base pointer-coarse:min-h-11"
						value={query}
						disabled={pending || disabled}
						onChange={(event) => onQueryChange(event.target.value)}
					/>
					{compact ? (
						<AppButton
							variant="primary"
							type="submit"
							isDisabled={!canSearch}
							className="pointer-coarse:min-h-11"
						>
							{message("search")}
						</AppButton>
					) : (
						<>
							{limitField}
							<Button type="submit" isDisabled={!canSearch}>
								{message("search")}
							</Button>
						</>
					)}
				</div>
			</form>
			{compact ? (
				<div className="flex min-w-0 flex-wrap items-start gap-x-4">
					{actions}
					<details className="min-w-0 text-sm text-[var(--muted)]">
						<summary className="w-fit cursor-pointer rounded-sm py-2 hover:text-[var(--ink)] focus-visible:outline-2 focus-visible:outline-[var(--accent)] pointer-coarse:py-3">
							{message("resultsPerPage")}
							{!pageLimit ? (
								<span
									id={`${id}-limit-hint`}
									className="ml-1 text-[var(--error)]"
								>
									{message("invalidPageSize")}
								</span>
							) : null}
						</summary>
						{limitField}
					</details>
				</div>
			) : (
				actions
			)}
			{pending ? (
				<p role="status" className="m-0 text-sm text-[var(--muted)]">
					{message(showProviders ? "searchingEditions" : "searching")}
				</p>
			) : null}
			{errors.map((error) =>
				error.onRetry ? (
					<div
						role="alert"
						className="mt-2 space-y-2 text-[var(--error)]"
						key={error.id}
					>
						<p>{error.message}</p>
						<Button onPress={error.onRetry} isDisabled={disabled}>
							{message("retryReading")}
						</Button>
					</div>
				) : (
					<p role="alert" className="mt-2 text-[var(--error)]" key={error.id}>
						{error.message}
					</p>
				),
			)}
			{results ? (
				<>
					{results.items.length === 0 ? (
						!pending &&
						!errors.length &&
						results.count === 0 && (
							<p role="status" className="m-0 text-sm text-[var(--muted)]">
								{message("noMatches")}
							</p>
						)
					) : (
						<ul
							className={`m-0 list-none divide-y divide-[var(--line)] rounded-lg border border-[var(--line)] p-0 ${compact ? "" : "max-h-64 overflow-y-auto"}`}
						>
							{results.items.map((item) => {
								const providerName = catalogName(item.provider);
								const details = editionDetails(item, message);
								const selected = isItemSelected(item, selection);
								return (
									<li
										key={JSON.stringify([item.provider, item.id])}
										className="flex items-start justify-between gap-2 px-3 py-2"
									>
										<div className="min-w-0 flex-1">
											<p className="m-0 font-medium wrap-anywhere">
												<span>{item.title}</span>
												{item.disambiguation ? (
													<span className="ml-1 text-sm font-normal text-[var(--muted)]">
														({item.disambiguation})
													</span>
												) : null}
											</p>
											{showProviders ? (
												<p className="mt-1 mb-0 flex flex-wrap items-center gap-x-2 gap-y-1 text-sm wrap-anywhere">
													<span className="rounded border border-[var(--line)] bg-[var(--raised)] px-1.5 py-0.5 text-xs text-[var(--muted)]">
														{providerName}
													</span>
													{item.artistCredit ? (
														<span>
															{message("releaseArtist", {
																artist: item.artistCredit,
															})}
														</span>
													) : null}
												</p>
											) : item.artistCredit ? (
												<p className="m-0 text-sm">
													{message("releaseArtist", {
														artist: item.artistCredit,
													})}
												</p>
											) : null}
											{details.length ? (
												<p className="mt-1 mb-0 text-xs text-[var(--muted)] wrap-anywhere">
													{details.join(" · ")}
												</p>
											) : null}
											{item.href && (
												<a
													className="text-sm underline underline-offset-2"
													href={item.href}
													target="_blank"
													rel="noopener noreferrer"
												>
													{locale === "ru"
														? "Открыть издание в "
														: "Open edition in "}
													{providerName}
												</a>
											)}
										</div>
										<Button
											aria-label={chooseLabel(
												item,
												selected,
												showProviders ? providerName : undefined,
												message,
											)}
											aria-pressed={selection ? selected : undefined}
											aria-disabled={disabled || selected || undefined}
											onPress={() => {
												if (disabled || selected) return;
												onSelectItem({ provider: item.provider, id: item.id });
											}}
										>
											{message(selected ? "selectedRelease" : "selectRelease")}
										</Button>
									</li>
								);
							})}
						</ul>
					)}
					{pageLimit > 0 && results.count > 0 && safeOffset < results.count ? (
						<div className="flex flex-wrap items-center gap-2">
							<span
								role="status"
								className="mr-auto text-sm text-[var(--muted)] tabular-nums"
							>
								{message("resultRange", {
									start: safeOffset + 1,
									end: Math.min(safeOffset + pageLimit, results.count),
									count: results.count,
								})}
							</span>
							{!compact || results.count > pageLimit ? (
								<>
									<Button
										onPress={onPrevious}
										isDisabled={disabled || safeOffset === 0 || pending}
									>
										{message("previous")}
									</Button>
									<Button
										onPress={onNext}
										isDisabled={
											disabled ||
											(errors.length > 0 && results.items.length < pageLimit) ||
											safeOffset + pageLimit >= results.count ||
											pending
										}
									>
										{message("next")}
									</Button>
								</>
							) : null}
						</div>
					) : null}
				</>
			) : null}
		</section>
	);
}
