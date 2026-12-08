import { type ComponentProps, useRef, useState } from "react";
import { navigateHash } from "../../app/hashLocation";
import { SourceDetailFeedbackView } from "./SourceDetailFeedbackView";
import {
	SourceInventoryOutlet,
	type SourceInventorySource,
} from "./SourceInventoryOutlet";
import { SourceNoticeView } from "./SourcePageFeedbackView";
import { SourceRootHeadingView } from "./SourceRootHeadingView";
import {
	SourceRootOverviewView,
	type SourceRootOverviewViewProps,
} from "./SourceRootOverviewView";
import { SourceRootRemovalDialog } from "./SourceRootRemovalDialog";
import {
	SourceRootSettingsView,
	type SourceRootSettingsViewProps,
} from "./SourceRootSettingsView";
import { SourceScanPanel } from "./SourceScanPanel";
import { renderSourceError, type SourceError } from "./sourceError";
import type {
	SourceRemovalSnapshot,
	SourceRootRemovalModel,
	SourceWriteNotice,
} from "./sourceRootCommands";
import { sourcesHref } from "./sourcesRoute";

/** Structured read feedback, or a demo-only persistent status notice. */
export type SourceRootDetailFeedback =
	| Omit<ComponentProps<typeof SourceDetailFeedbackView>, "locale">
	| string;

/** Panel data only: this tree supplies the locale to the shared scan panel. */
export type SourceScanModel = Omit<
	ComponentProps<typeof SourceScanPanel>,
	"locale"
>;

export type SourceRootDetailViewProps<P extends object = Record<never, never>> =
	{
		locale: "en" | "ru";
		headingId: string;
		heading: Omit<ComponentProps<typeof SourceRootHeadingView>, "locale">;
		feedback?: SourceRootDetailFeedback;
		scan?: SourceScanModel;
		inventory?: SourceInventorySource<P>;
		overview?: Omit<SourceRootOverviewViewProps, "locale" | "onRemove">;
		settings?: Omit<SourceRootSettingsViewProps, "locale">;
		removal?: SourceRootRemovalModel;
	};

export const sourcePublicationsNote = {
	en: "An unavailable source does not remove existing managed publications.",
	ru: "Недоступность источника не удаляет существующие управляемые публикации.",
} as const;

// One section order for the prototype and the application: heading, read
// feedback, scan, inventory, root overview, settings, then the publication
// note. An inventory reader mounts only while the root exists and keeps its
// own pagination lifecycle.
export function SourceRootDetailView<P extends object = Record<never, never>>({
	locale,
	headingId,
	heading,
	feedback,
	scan,
	inventory,
	overview,
	settings,
	removal,
	notice,
	onNotice,
}: SourceRootDetailViewProps<P> & {
	notice?: string;
	onNotice: (notice?: SourceWriteNotice | SourceError) => void;
}) {
	const [confirmation, setConfirmation] = useState<SourceRemovalSnapshot>();
	const [pending, setPending] = useState(false);
	const [removeError, setRemoveError] = useState<SourceError>();
	const inFlight = useRef(false);
	const busy = pending || Boolean(removal?.busy);

	function openRemoval() {
		if (!removal) return;
		if (removal.activeWork) {
			onNotice({ type: "message", key: "rootActive" });
			return;
		}
		setRemoveError(undefined);
		setConfirmation({ ...removal.snapshot });
	}

	async function confirmRemoval() {
		if (!confirmation || !removal || busy || inFlight.current) return;
		inFlight.current = true;
		setPending(true);
		setRemoveError(undefined);
		const startingHash = window.location.hash;
		try {
			const result = await removal.remove(confirmation);
			// A completed write must not pull the user back from another page.
			if (window.location.hash !== startingHash) return;
			if (result.ok) {
				setConfirmation(undefined);
				onNotice(result.notice);
				navigateHash(sourcesHref);
			} else if (result.reason === "rejected") {
				setRemoveError(result.error);
			} else {
				setConfirmation(undefined);
				onNotice({
					type: "message",
					key: result.reason === "activeWork" ? "rootActive" : "rootChanged",
				});
			}
		} catch {
			setRemoveError({ type: "message", key: "deleteUnavailable" });
		} finally {
			inFlight.current = false;
			setPending(false);
		}
	}

	return (
		<>
			<section aria-labelledby={headingId} className="grid min-w-0 gap-[14px]">
				<SourceRootHeadingView {...heading} locale={locale} />
				{typeof feedback === "string" ? (
					<SourceNoticeView message={feedback} />
				) : (
					feedback && <SourceDetailFeedbackView {...feedback} locale={locale} />
				)}
				{notice && <SourceNoticeView message={notice} />}
				{scan && <SourceScanPanel {...scan} locale={locale} />}
				{inventory && (
					<SourceInventoryOutlet source={inventory} locale={locale} />
				)}
				{overview && (
					<SourceRootOverviewView
						{...overview}
						locale={locale}
						onRemove={removal && openRemoval}
					/>
				)}
				{settings && (
					<SourceRootSettingsView
						{...settings}
						locale={locale}
						disabled={settings.disabled || Boolean(confirmation)}
					/>
				)}
				{overview && <p className="m-0">{sourcePublicationsNote[locale]}</p>}
			</section>
			{removal && confirmation && (
				<SourceRootRemovalDialog
					locale={locale}
					path={confirmation.path}
					count={confirmation.locationCount}
					busy={busy}
					error={removeError && renderSourceError(removeError, locale)}
					onCancel={() => setConfirmation(undefined)}
					onConfirm={() => void confirmRemoval()}
				/>
			)}
		</>
	);
}
