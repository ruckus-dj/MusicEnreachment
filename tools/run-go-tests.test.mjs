import assert from "node:assert/strict";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { EventEmitter } from "node:events";
import { PassThrough } from "node:stream";
import { test } from "node:test";
import { consumeJSONLines, createAggregator, prepareGoCache, runGoTests as runScheduled } from "./run-go-tests.mjs";

// Exercise the ./... fallback without invoking Go from a unit test.
function runGoTests(options) {
	return runScheduled({ list: () => ({ status: 1 }), ...options });
}

test("JSON event aggregation reports package elapsed and conservative runtime", () => {
	const aggregate = createAggregator();
	for (const event of [
		{ Package: "p", Action: "run", Test: "TestA" },
		{ Package: "p", Action: "pass", Test: "TestA" },
		{ Package: "p", Action: "run", Test: "TestB/child" },
		{ Package: "p", Action: "pass", Test: "TestB/child" },
		{ Package: "p", Action: "output", Output: "testpostgres: created database\n" },
		{ Package: "p", Action: "pass", Elapsed: 4 },
		{ Package: "q", Action: "pass", Elapsed: 2 },
	]) aggregate.accept(JSON.stringify(event));
	const summary = aggregate.summary(8);
	assert.equal(summary.wallSeconds, 8);
	assert.equal(summary.packageElapsedLowerBoundSeconds, 4);
	assert.equal(summary.packages.p.topLevelTests, 2);
	assert.equal(summary.packages.p.leafTests, 2);
	assert.equal(summary.packages.p.elapsedSeconds, 4);
	assert.deepEqual(summary.packageCounts, { pass: 2, fail: 0, skip: 0 });
	assert.deepEqual(summary.testpostgres, ["testpostgres: created database"]);
});

test("stream parser handles chunk boundaries and a final unterminated line", async () => {
	const input = new PassThrough();
	const lines = [];
	const done = consumeJSONLines(input, (line) => lines.push(line));
	input.write('{"Action":"pass",');
	input.end('"Package":"p"}');
	await done;
	assert.deepEqual(lines, ['{"Action":"pass","Package":"p"}']);
});

test("go cache is reused while it stays under the budget", async (t) => {
	const tmp = await mkdtemp(path.join(tmpdir(), "go-cache-"));
	t.after(() => rm(tmp, { recursive: true, force: true }));
	const cleaned = [];
	const result = prepareGoCache({
		env: {},
		tmpdir: tmp,
		budgetBytes: 1024 ** 3,
		measureKiB: () => 1024,
		cleanCache: (dir) => cleaned.push(dir),
	});
	assert.equal(result.dir, path.join(tmp, "melotrove-go-cache"));
	assert.equal(result.trimmed, false);
	assert.deepEqual(cleaned, []);
});

test("go cache above the budget is cleared in place, never copied", async (t) => {
	const tmp = await mkdtemp(path.join(tmpdir(), "go-cache-"));
	t.after(() => rm(tmp, { recursive: true, force: true }));
	const cleaned = [];
	const result = prepareGoCache({
		env: {},
		tmpdir: tmp,
		budgetBytes: 1024 ** 3,
		measureKiB: () => 2 * 1024 * 1024,
		cleanCache: (dir) => cleaned.push(dir),
	});
	assert.equal(result.dir, path.join(tmp, "melotrove-go-cache"));
	assert.equal(result.trimmed, true);
	assert.deepEqual(cleaned, [result.dir]);
});

test("the same budget applies to an explicit GOCACHE", async (t) => {
	const dir = await mkdtemp(path.join(tmpdir(), "go-explicit-"));
	t.after(() => rm(dir, { recursive: true, force: true }));
	const cleaned = [];
	const result = prepareGoCache({
		env: { GOCACHE: dir }, measureKiB: () => 13 * 1024 ** 2,
		cleanCache: (cache) => cleaned.push(cache),
	});
	assert.equal(result.trimmed, true);
	assert.deepEqual(cleaned, [dir]);
});

test("cache maintenance skips unknown sizes and surfaces failed cleanup", async (t) => {
	const tmp = await mkdtemp(path.join(tmpdir(), "go-cache-"));
	t.after(() => rm(tmp, { recursive: true, force: true }));
	const options = { env: {}, tmpdir: tmp, budgetBytes: 1024, cleanCache: assert.fail };
	for (const size of [null, 1]) {
		assert.equal(prepareGoCache({ ...options, measureKiB: () => size }).trimmed, false);
	}
	assert.throws(() => prepareGoCache({
		...options, measureKiB: () => 2, cleanCache: () => { throw new Error("cleanup failed"); },
	}), /cleanup failed/);
});

function fakeProcess({ code = 0, signal = null, json = "", stderr = "", error } = {}) {
	const child = new EventEmitter();
	child.stdout = new PassThrough();
	child.stderr = new PassThrough();
	child.killedWith = [];
	child.kill = (requested) => {
		child.killedWith.push(requested);
		finish(null, requested);
		return true;
	};
	function finish(exitCode = code, exitSignal = signal) {
		child.stdout.end(json);
		child.stderr.end(stderr);
		process.nextTick(() => {
			if (error) child.emit("error", error);
			child.emit("close", exitCode, exitSignal);
		});
	}
	return { child, finish };
}

async function fixture(t) {
	const root = await mkdtemp(path.join(tmpdir(), "run-go-tests-"));
	t.after(() => rm(root, { recursive: true, force: true }));
	const output = new PassThrough();
	const errors = new PassThrough();
	let stdoutText = "";
	let stderrText = "";
	output.on("data", (chunk) => { stdoutText += chunk; });
	errors.on("data", (chunk) => { stderrText += chunk; });
	return {
		root,
		output,
		errors,
		get stdoutText() { return stdoutText; },
		get stderrText() { return stderrText; },
	};
}

const passEvent = `${JSON.stringify({ Package: "p", Action: "pass", Elapsed: 0.2 })}\n`;

test("a failed test run still checks growth in the exact cache it used", async (t) => {
	const f = await fixture(t);
	const fake = fakeProcess({ code: 7 });
	const checks = [];
	let code;
	await runGoTests({
		root: f.root, cacheBudgetBytes: 1234,
		prepareCache: (options) => { checks.push(options); return { dir: f.root }; },
		spawnProcess: () => { process.nextTick(fake.finish); return fake.child; },
		stdout: f.output, stderr: f.errors, setExitCode: (value) => { code = value; },
	});
	assert.equal(code, 7);
	assert.deepEqual(checks.map((check) => check.budgetBytes), [1234, 1234]);
	assert.equal(checks[1].env.GOCACHE, f.root);
});

test("runner finalizes artifacts on success and includes the final JSON line", async (t) => {
	const f = await fixture(t);
	const fake = fakeProcess({ json: passEvent.trimEnd() });
	let invokedWith;
	const result = await runGoTests({
		root: f.root,
		spawnProcess: (...args) => { invokedWith = args; process.nextTick(fake.finish); return fake.child; },
		prepareCache: () => ({ dir: "/go-cache-under-test" }),
		stdout: f.output,
		stderr: f.errors,
		propagateSignal: assert.fail,
	});
	assert.equal(invokedWith[0], "go");
	assert.deepEqual(invokedWith[1], [
		"test",
		"-json",
		"-tags=integration",
		"-count=1",
		"-p",
		"8",
		"-parallel",
		"8",
		"./...",
	]);
	assert.deepEqual(invokedWith[2], {
		cwd: path.join(f.root, "backend"),
		env: { ...process.env, GOCACHE: "/go-cache-under-test" },
		stdio: ["inherit", "pipe", "pipe"],
	});
	assert.equal(result.packages.p.status, "pass");
	assert.equal((await readFile(path.join(f.root, "build/test-results/go.jsonl"), "utf8")), passEvent.trimEnd());
	assert.deepEqual(JSON.parse(await readFile(path.join(f.root, "build/test-results/go-summary.json"), "utf8")).packageCounts, { pass: 1, fail: 0, skip: 0 });
});

test("runner replays complete diagnostics on nonzero exit after artifacts finish", async (t) => {
	const f = await fixture(t);
	const diagnostic = JSON.stringify({ Package: "p", Action: "output", Output: "FAIL detail\n" });
	const fake = fakeProcess({ code: 7, json: `${diagnostic}\n`, stderr: "compiler diagnostic\n" });
	let exitCode;
	await runGoTests({ root: f.root, prepareCache: () => ({ dir: f.root }), spawnProcess: () => { process.nextTick(fake.finish); return fake.child; }, stdout: f.output, stderr: f.errors, setExitCode: (code) => { exitCode = code; } });
	assert.equal(exitCode, 7);
	assert.match(f.stdoutText, /FAIL detail/);
	assert.match(f.stderrText, /compiler diagnostic/);
	assert.equal(await readFile(path.join(f.root, "build/test-results/go.jsonl"), "utf8"), `${diagnostic}\n`);
	assert.equal(await readFile(path.join(f.root, "build/test-results/go.stderr.txt"), "utf8"), "compiler diagnostic\n");
});

test("runner finalizes artifacts after spawn errors", async (t) => {
	const f = await fixture(t);
	const expected = new Error("missing go");
	const fake = fakeProcess({ error: expected });
	await assert.rejects(runGoTests({ root: f.root, prepareCache: () => ({ dir: f.root }), spawnProcess: () => { process.nextTick(fake.finish); return fake.child; }, stdout: f.output, stderr: f.errors }), expected);
	assert.ok(await readFile(path.join(f.root, "build/test-results/go.jsonl")));
	assert.ok(await readFile(path.join(f.root, "build/test-results/go-summary.json")));
});

test("runner forwards parent cancellation and propagates it after child close", async (t) => {
	const f = await fixture(t);
	const signals = new EventEmitter();
	const fake = fakeProcess();
	let propagated;
	const running = runGoTests({
		root: f.root,
		prepareCache: () => ({ dir: f.root }),
		spawnProcess: () => { process.nextTick(() => signals.emit("SIGTERM")); return fake.child; },
		signals,
		stdout: f.output,
		stderr: f.errors,
		propagateSignal: (signal) => { propagated = signal; },
	});
	await running;
	assert.deepEqual(fake.child.killedWith, ["SIGTERM"]);
	assert.equal(propagated, "SIGTERM");
	assert.equal(signals.listenerCount("SIGTERM"), 0);
});

test("tagged scheduling preserves new packages, diagnostics and failures in either batch", async (t) => {
	const persistence = "github.com/ruckus/MusicEnreachment/backend/internal/persistence";
	for (const codes of [[7, 0], [0, 9], [7, 9], [0, 0]]) {
		const f = await fixture(t);
		const calls = [];
		let exitCode = 0;
		const summary = await runGoTests({
			root: f.root,
			prepareCache: () => ({ dir: f.root }),
			list(command, args, options) {
				assert.equal(command, "go");
				assert.deepEqual(args, ["list", "-tags=integration", "./..."]);
				assert.equal(options.env.GOCACHE, f.root);
				return { status: 0, stdout: ["jobs", persistence, "new/package", ""].join("\r\n") };
			},
			spawnProcess(command, args) {
				const code = codes[calls.length];
				const packages = args.slice(8);
				calls.push(packages);
				const json = packages.map((pkg) => JSON.stringify({
					Package: pkg, Action: code ? "fail" : "pass",
				}) + "\n").join("");
				const fake = fakeProcess({ code, json, stderr: "batch " + calls.length + "\n" });
				process.nextTick(fake.finish);
				return fake.child;
			},
			stdout: f.output,
			stderr: f.errors,
			setExitCode: (code) => { exitCode = code; },
		});
		assert.deepEqual(calls, [[persistence], ["jobs", "new/package"]]);
		assert.equal(exitCode, codes[0] || codes[1]);
		assert.equal(summary.packageCounts.fail, (codes[0] ? 1 : 0) + (codes[1] ? 2 : 0));
		assert.deepEqual(Object.keys(summary.packages), calls.flat());
		assert.equal(await readFile(path.join(f.root, "build/test-results/go.stderr.txt"), "utf8"), "batch 1\nbatch 2\n");
		if (exitCode) assert.match(f.stdoutText, /new\/package/);
	}
});
