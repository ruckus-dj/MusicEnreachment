import { useEffect, useId, useLayoutEffect, useRef, useState } from "react";
import {
	Input,
	Label,
	Radio,
	RadioGroup,
	TextField,
} from "react-aria-components";
import { AppButton } from "../../components/AppButton";
import { DirectoryPathFieldView } from "../../components/DirectoryPathFieldView";
import type { BrowseDirectory } from "../../components/DirectoryPickerView";
import { renderSourceError, type SourceError } from "./sourceError";
import type { SourceWriteNotice } from "./sourceRootCommands";

type SourceRegistrationMode = "in_place" | "staged";

type SourceRegistrationErrorKey =
	| "nameRequired"
	| "directoryRequired"
	| "modeRequired"
	| "pathOverlap";

export const sourceRegistrationMessages = {
	en: {
		newSource: "New source",
		name: "Source name",
		namePlaceholder: "For example, Music library",
		serverDirectory: "Server directory",
		onlyDirectory: "Choose a directory; files are not uploaded.",
		processingMode: "Processing mode · choose explicitly",
		inPlace: "In place",
		inPlaceHelp: "Analysis reads the original file without modifying it.",
		staged: "Using a work copy",
		stagedHelp:
			"Processing uses an application-owned audio copy in the shared server work directory. The directory is required for processing, not for adding or scanning a source.",
		sourcePolicy: "Analysis does not modify originals.",
		sourceTableHelp:
			"Analysis leaves original files unchanged. Mode changes apply to future processing.",
		nameRequired: "Enter a source name.",
		directoryRequired: "Choose a server directory.",
		modeRequired:
			"Choose a processing mode explicitly: In place or Using a work copy.",
		pathOverlap:
			"This source directory overlaps the shared work, tools, or publication directory.",
		addSource: "Add source",
		cancel: "Cancel",
	},
	ru: {
		newSource: "Новый источник",
		name: "Имя источника",
		namePlaceholder: "Например, Музыкальная библиотека",
		serverDirectory: "Каталог на сервере",
		onlyDirectory: "Выберите каталог; файлы не загружаются.",
		processingMode: "Режим обработки · выберите явно",
		inPlace: "На месте",
		inPlaceHelp: "Анализ читает исходный файл, не изменяя его.",
		staged: "Через рабочую копию",
		stagedHelp:
			"Для обработки используется принадлежащая приложению рабочая копия аудио в общей рабочей папке сервера. Папка требуется для обработки, но не для добавления или сканирования источника.",
		sourcePolicy: "Анализ не изменяет исходники.",
		sourceTableHelp:
			"Анализ не изменяет исходные файлы. Изменение режима применяется к будущей обработке.",
		nameRequired: "Укажите имя источника.",
		directoryRequired: "Выберите каталог на сервере.",
		modeRequired:
			"Явно выберите режим обработки: «На месте» или «Через рабочую копию».",
		pathOverlap:
			"Каталог источника пересекается с общей рабочей папкой, каталогом инструментов или каталогом публикации.",
		addSource: "Добавить источник",
		cancel: "Отмена",
	},
} as const;

export function useSourceRegistrationFocus(open: boolean) {
	const triggerId = useId();
	const returning = useRef(false);
	useLayoutEffect(() => {
		if (open || !returning.current) return;
		returning.current = false;
		document.getElementById(triggerId)?.focus();
	}, [open, triggerId]);
	return {
		triggerId,
		restoreOnClose: () => {
			returning.current = true;
		},
	};
}

export type SourceRegistrationInput = {
	name: string;
	path: string;
	mode: SourceRegistrationMode;
};

export type SourceRegistrationResult =
	| { ok: true; id: string; notice?: SourceWriteNotice }
	| { ok: false; error: "pathOverlap" | SourceError };

export type SourceRegistrationCommands = {
	/** Persist a directory registration only; do not scan or navigate. */
	register: (
		input: SourceRegistrationInput,
	) => Promise<SourceRegistrationResult>;
} & (
	| {
			browse: BrowseDirectory;
			initialPath?: string;
			resolveInitialPath?: (value: string) => string;
	  }
	| { browse?: never; initialPath: string; resolveInitialPath?: never }
);

type SourceRegistrationViewProps = {
	locale: "en" | "ru";
	commands: SourceRegistrationCommands;
	onRegistered: (id: string, notice?: SourceWriteNotice) => void;
	onCancel: () => void;
};

const modeChoice =
	"group flex min-h-11 cursor-pointer items-center gap-2.5 rounded-lg border border-[var(--line)] px-3.5 py-2.5 text-sm text-[var(--ink)] hover:border-[var(--control)] hover:bg-[var(--raised)] data-[selected]:border-[var(--accent)] data-[selected]:bg-[var(--accent-soft)] data-[focus-visible]:outline-2 data-[focus-visible]:outline-[var(--accent)] data-[focus-visible]:outline-offset-2";
const modeHelp = "m-0 ml-8 text-xs text-[var(--muted)]";
const radioIndicator =
	"size-4 flex-none rounded-full border border-[var(--control)] bg-[var(--surface)] group-data-[selected]:border-[5px] group-data-[selected]:border-[var(--accent)]";

export function SourceRegistrationView({
	locale,
	commands,
	onRegistered,
	onCancel,
}: SourceRegistrationViewProps) {
	const copy = sourceRegistrationMessages[locale];
	const [name, setName] = useState("");
	const [path, setPath] = useState(commands.initialPath ?? "");
	const [mode, setMode] = useState<SourceRegistrationMode | "">("");
	const [saving, setSaving] = useState(false);
	const [failure, setFailure] = useState<
		SourceRegistrationErrorKey | SourceError
	>();
	const error =
		typeof failure === "string"
			? copy[failure]
			: failure && renderSourceError(failure, locale);
	const titleId = useId();
	const nameId = useId();
	const pathId = useId();
	const nameField = useRef<HTMLInputElement>(null);
	const alert = useRef<HTMLParagraphElement>(null);
	const inFlight = useRef(false);
	const mounted = useRef(false);

	useLayoutEffect(() => {
		mounted.current = true;
		nameField.current?.focus();
		return () => {
			mounted.current = false;
		};
	}, []);

	useEffect(() => {
		if (error) alert.current?.focus();
	}, [error]);

	async function submit() {
		if (inFlight.current) return;
		const trimmedName = name.trim();
		if (!trimmedName) return setFailure("nameRequired");
		if (!path.trim()) return setFailure("directoryRequired");
		if (!mode) return setFailure("modeRequired");

		inFlight.current = true;
		setSaving(true);
		setFailure(undefined);
		const startingHash = window.location.hash;
		try {
			const result = await commands.register({ name: trimmedName, path, mode });
			if (!mounted.current) return;
			if (!result.ok) setFailure(result.error);
			// A completed write must not pull the user back from another page.
			else if (window.location.hash === startingHash)
				onRegistered(result.id, result.notice);
		} catch {
			if (mounted.current)
				setFailure({ type: "message", key: "requestFailed" });
		} finally {
			inFlight.current = false;
			if (mounted.current) setSaving(false);
		}
	}

	return (
		<form
			aria-labelledby={titleId}
			className="grid min-w-0 gap-4 rounded-xl border border-[var(--line)] bg-[var(--surface)] p-5"
			onSubmit={(event) => {
				event.preventDefault();
				void submit();
			}}
		>
			<h2 id={titleId} className="m-0 text-base font-semibold">
				{copy.newSource}
			</h2>
			<TextField
				value={name}
				onChange={setName}
				isDisabled={saving}
				validationBehavior="aria"
				className="grid min-w-0 gap-1.5"
			>
				<Label className="text-sm font-medium text-[var(--ink)]">
					{copy.name}
				</Label>
				<Input
					id={nameId}
					ref={nameField}
					placeholder={copy.namePlaceholder}
					className="h-9 w-full min-w-0 rounded-lg border border-[var(--control)] bg-[var(--surface)] px-3 text-sm text-[var(--ink)] placeholder:text-[var(--muted)] hover:border-[var(--control)] focus-visible:border-[var(--accent)] focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:outline-offset-0 disabled:bg-[var(--raised)] disabled:text-[var(--muted)] pointer-coarse:h-10"
				/>
			</TextField>
			{commands.browse ? (
				<DirectoryPathFieldView
					id={pathId}
					label={copy.serverDirectory}
					value={path}
					onSelect={setPath}
					disabled={saving}
					description={copy.onlyDirectory}
					browse={commands.browse}
					locale={locale}
					resolveInitialPath={commands.resolveInitialPath}
				/>
			) : (
				<div className="grid min-w-0 gap-1.5">
					<label htmlFor={pathId} className="text-sm font-medium">
						{copy.serverDirectory}
					</label>
					<input
						id={pathId}
						readOnly
						value={path}
						className="h-9 min-w-0 rounded-lg border border-[var(--control)] bg-[var(--surface)] px-3 font-mono text-xs"
					/>
				</div>
			)}
			<RadioGroup
				className="grid gap-1"
				aria-label={copy.processingMode}
				value={mode}
				isDisabled={saving}
				onChange={(value) => setMode(value as SourceRegistrationMode)}
			>
				<Radio className={modeChoice} value="in_place">
					<span aria-hidden="true" className={radioIndicator} />
					{copy.inPlace}
				</Radio>
				<p className={modeHelp}>{copy.inPlaceHelp}</p>
				<Radio className={modeChoice} value="staged">
					<span aria-hidden="true" className={radioIndicator} />
					{copy.staged}
				</Radio>
				<p className={modeHelp}>{copy.stagedHelp}</p>
			</RadioGroup>
			<p className="m-0 text-sm text-[var(--muted)]">{copy.sourcePolicy}</p>
			{error && (
				<p
					ref={alert}
					tabIndex={-1}
					role="alert"
					className="m-0 text-sm font-medium text-[var(--error)]"
				>
					{error}
				</p>
			)}
			<div className="flex flex-wrap items-center gap-2">
				<AppButton type="submit" variant="primary" isDisabled={saving}>
					{copy.addSource}
				</AppButton>
				<AppButton onPress={onCancel} isDisabled={saving}>
					{copy.cancel}
				</AppButton>
			</div>
		</form>
	);
}
