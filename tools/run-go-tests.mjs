import { spawn, spawnSync } from "node:child_process";
import { createReadStream, createWriteStream, mkdirSync } from "node:fs";
import { mkdir, writeFile } from "node:fs/promises";
import { once } from "node:events";
import { createInterface } from "node:readline";
import { pipeline } from "node:stream/promises";
import { fileURLToPath } from "node:url";
import os from "node:os";
import path from "node:path";

export const defaultCacheBudgetBytes = 12 * 1024 ** 3;

export function goCacheDir(env = process.env, tmpdir = os.tmpdir()) {
	return env.GOCACHE || path.join(tmpdir, "melotrove-go-cache");
}

function measureDirectoryKiB(dir) {
	const measured = spawnSync("du", ["-sk", dir], { encoding: "utf8" });
	if (measured.status !== 0) return null;
	const size = Number.parseInt(measured.stdout, 10);
	return Number.isSafeInteger(size) && size >= 0 ? size : null;
}

function clearGoCache(dir, env) {
	const result = spawnSync("go", ["clean", "-cache"], {
		env: { ...process.env, ...env, GOCACHE: dir },
		stdio: "inherit",
	});
	if (result.error) throw result.error;
	if (result.status !== 0) throw new Error(`go clean -cache failed: ${result.signal ?? result.status}`);
}

export function prepareGoCache({
	env = process.env,
	tmpdir = os.tmpdir(),
	budgetBytes = defaultCacheBudgetBytes,
	measureKiB = measureDirectoryKiB,
	cleanCache = clearGoCache,
} = {}) {
	const dir = goCacheDir(env, tmpdir);
	if (!path.isAbsolute(dir)) throw new Error("GOCACHE must be an absolute path");
	mkdirSync(dir, { recursive: true });
	const sizeKiB = measureKiB(dir);
	if (sizeKiB === null || sizeKiB * 1024 <= budgetBytes) return { dir, trimmed: false, sizeKiB };
	cleanCache(dir, env);
	return { dir, trimmed: true, sizeKiB };
}

export function createAggregator() {
	const packages = {};
	const metrics = [];
	return {
		accept(line) {
			let event;
			try {
				event = JSON.parse(line);
			} catch {
				return;
			}
			const pkg = event.Package;
			if (!pkg) return;
			const info = (packages[pkg] ??= {
				tests: new Set(),
				status: null,
				elapsed: null,
			});
			if (event.Test && ["run", "pass", "fail", "skip"].includes(event.Action)) {
				info.tests.add(event.Test);
			}
			if (event.Action === "output" && /testpostgres/i.test(event.Output ?? "")) {
				metrics.push(event.Output.trimEnd());
			}
			if (["pass", "fail", "skip"].includes(event.Action) && !event.Test) {
				info.status = event.Action;
				info.elapsed = event.Elapsed ?? null;
			}
		},
		summary(wallSeconds) {
			const result = Object.fromEntries(
				Object.entries(packages).map(([pkg, info]) => {
					const tests = [...info.tests];
					return [
						pkg,
						{
							status: info.status,
							elapsedSeconds: info.elapsed,
							topLevelTests: new Set(tests.map((name) => name.split("/")[0])).size,
							leafTests: tests.filter(
								(name) => !tests.some((other) => other.startsWith(`${name}/`)),
							).length,
						},
					];
				}),
			);
			return {
				wallSeconds,
				subprocessWallSecondsIncludesCompile: true,
				packageElapsedLowerBoundSeconds: Math.max(
					0,
					...Object.values(result).map((pkg) => pkg.elapsedSeconds ?? 0),
				),
				packages: result,
				packageCounts: Object.fromEntries(
					["pass", "fail", "skip"].map((status) => [
						status,
						Object.values(result).filter((pkg) => pkg.status === status).length,
					]),
				),
				testpostgres: metrics,
			};
		},
	};
}

export function consumeJSONLines(stream, onLine) {
	const lines = createInterface({ input: stream, crlfDelay: Infinity });
	return new Promise((resolve, reject) => {
		lines.on("line", onLine);
		lines.on("close", resolve);
		lines.on("error", reject);
	});
}

const persistencePackage = "github.com/ruckus/MusicEnreachment/backend/internal/persistence";
const integrationTag = "-tags=integration";

// Use exactly Go's tagged package discovery. If enumeration fails (including
// malformed packages), let the ordinary ./... invocation report diagnostics.
function schedule(options, list) {
	const result = list("go", ["list", integrationTag, "./..."], {
		...options, encoding: "utf8", maxBuffer: 16 * 1024 * 1024,
	});
	if (result.error || result.status !== 0) return [["./..."]];
	const packages = result.stdout.trim().split(/\r?\n/);
	const remaining = packages.filter((pkg) => pkg !== persistencePackage);
	if (!remaining.length || remaining.length + 1 !== packages.length) return [["./..."]];
	return [[persistencePackage], remaining];
}

export async function runGoTests({
	root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), ".."),
	spawnProcess = spawn,
	list = spawnSync,
	signals = process,
	stdout = process.stdout,
	stderr = process.stderr,
	propagateSignal = (signal) => process.kill(process.pid, signal),
	setExitCode = (code) => { process.exitCode = code; },
	cacheBudgetBytes = defaultCacheBudgetBytes,
	prepareCache = prepareGoCache,
} = {}) {
	const started = process.hrtime.bigint();
	const gocache = prepareCache({ budgetBytes: cacheBudgetBytes }).dir;
	const outputDir = path.resolve(root, "build/test-results");
	await mkdir(outputDir, { recursive: true });
	const jsonPath = path.join(outputDir, "go.jsonl");
	const stderrPath = path.join(outputDir, "go.stderr.txt");
	const aggregator = createAggregator();
	const options = {
		cwd: path.join(root, "backend"),
		env: { ...process.env, GOCACHE: gocache },
	};
	const batches = schedule(options, list);
	let failure;
	let interrupted;
	for (const [index, packages] of batches.entries()) {
		const result = await runBatch({
			packages, options, spawnProcess, signals, aggregator,
			jsonPath, stderrPath, append: index > 0,
		});
		if (result.error || result.signal) {
			interrupted = result;
			break;
		}
		// A test failure must not prevent coverage of the remaining packages.
		if (result.code !== 0) failure ??= result.code ?? 1;
	}
	// A single build can exceed the budget, even when starting from an empty cache.
	// Keep test diagnostics and cancellation authoritative if cleanup also fails.
	let cleanupError;
	try {
		prepareCache({ budgetBytes: cacheBudgetBytes, env: { ...process.env, GOCACHE: gocache } });
	} catch (error) {
		cleanupError = error;
		stderr.write(`Go cache cleanup failed: ${error.message}\n`);
	}
	const wallSeconds = Number(process.hrtime.bigint() - started) / 1e9;
	const summary = aggregator.summary(wallSeconds);
	await writeFile(
		path.join(outputDir, "go-summary.json"),
		`${JSON.stringify(summary, null, 2)}\n`,
	);
	if (interrupted || failure) {
		await replay(jsonPath, stdout);
		await replay(stderrPath, stderr);
		if (interrupted?.error) throw interrupted.error;
		if (interrupted?.signal) propagateSignal(interrupted.signal);
		else setExitCode(failure);
	} else if (cleanupError) {
		throw cleanupError;
	}
	return summary;
}

async function runBatch({
	packages, options, spawnProcess, signals, aggregator, jsonPath, stderrPath, append,
}) {
	const flags = append ? "a" : "w";
	const raw = createWriteStream(jsonPath, { flags });
	const errors = createWriteStream(stderrPath, { flags });
	const child = spawnProcess(
		"go",
		[
			"test",
			"-json",
			integrationTag,
			"-count=1",
			"-p",
			"8",
			"-parallel",
			"8",
			...packages,
		],
		{
			...options,
			stdio: ["inherit", "pipe", "pipe"],
		},
	);
	let captureFailure;
	let captureKillSent = false;
	const failCapture = (error) => {
		captureFailure ??= error;
		if (!captureKillSent) {
			captureKillSent = true;
			child.kill();
		}
	};
	const rawDone = pipeline(child.stdout, raw).catch((error) => failCapture(error));
	const stderrDone = pipeline(child.stderr, errors).catch((error) => failCapture(error));
	const parseDone = consumeJSONLines(child.stdout, (line) => {
		aggregator.accept(line);
		let event;
		try {
			event = JSON.parse(line);
		} catch {
			return;
		}
		if (event.Package && !event.Test && ["pass", "fail"].includes(event.Action)) {
			console.log(`${event.Action.toUpperCase()} ${event.Package} (${event.Elapsed ?? 0}s)`);
		}
		if (event.Action === "output" && /testpostgres/i.test(event.Output ?? "")) {
			process.stdout.write(event.Output);
		}
	}).catch((error) => failCapture(error));
	let spawnError;
	let requestedSignal;
	const cancel = (signal) => {
		if (!requestedSignal) {
			requestedSignal = signal;
			child.kill(signal);
		}
	};
	const handlers = new Map(
		["SIGINT", "SIGTERM"].map((signal) => [signal, () => cancel(signal)]),
	);
	for (const [signal, handler] of handlers) signals.on(signal, handler);
	child.on("error", (error) => {
		spawnError = error;
		child.stdout.destroy();
		child.stderr.destroy();
	});
	const exit = await new Promise((resolve) =>
		child.on("close", (code, signal) => resolve({ code, signal })),
	);
	for (const [signal, handler] of handlers) signals.off(signal, handler);
	const streamResults = await Promise.allSettled([parseDone, rawDone, stderrDone]);
	const streamFailure = streamResults.find((result) => result.status === "rejected");
	return {
		code: exit.code,
		signal: requestedSignal ?? exit.signal,
		error: spawnError ?? captureFailure ?? streamFailure?.reason,
	};
}

async function replay(filename, destination) {
	for await (const chunk of createReadStream(filename)) {
		if (!destination.write(chunk)) await once(destination, "drain");
	}
}

if (
	process.argv[1] &&
	fileURLToPath(import.meta.url) === path.resolve(process.argv[1])
) {
	runGoTests().catch((error) => {
		console.error(error);
		process.exitCode = 1;
	});
}
