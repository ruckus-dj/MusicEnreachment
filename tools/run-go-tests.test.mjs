import assert from "node:assert/strict";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { EventEmitter } from "node:events";
import { PassThrough } from "node:stream";
import { test } from "node:test";
import { consumeJSONLines, createAggregator, prepareGoCache, runGoTests as runScheduled } from "./run-go-tests.mjs";

const persistence = "github.com/ruckus/MusicEnreachment/backend/internal/persistence";
const testArgs = ["test", "-json", "-tags=integration", "-count=1", "-p", "8", "-parallel", "8"];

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
	assert.deepEqual(invokedWith[1], [...testArgs, "./..."]);
	assert.deepEqual(invokedWith[2], {
		cwd: path.join(f.root, "backend"),
		env: { ...process.env, GOCACHE: "/go-cache-under-test" },
		stdio: ["inherit", "pipe", "pipe"],
	});
	assert.equal(result.packages.p.status, "pass");
	assert.equal((await readFile(path.join(f.root, "build/test-results/go.jsonl"), "utf8")), passEvent.trimEnd());
	assert.deepEqual(JSON.parse(await readFile(path.join(f.root, "build/test-results/go-summary.json"), "utf8")).packageCounts, { pass: 1, fail: 0, skip: 0 });
});

test("duplicate packages or missing persistence fall back to ./...", async (t) => {
	const f = await fixture(t);
	for (const stdout of [`jobs\n${persistence}\njobs`, "jobs\nnew/package"]) {
		const calls = [];
		await runGoTests({
			root: f.root,
			prepareCache: () => ({ dir: f.root }),
			list: () => ({ status: 0, stdout }),
			spawnProcess(command, args) {
				assert.equal(command, "go");
				calls.push(args);
				const fake = fakeProcess();
				process.nextTick(fake.finish);
				return fake.child;
			},
		});
		assert.deepEqual(calls, [[...testArgs, "./..."]]);
	}
});

test("one Go run preserves interleaved package events and replays diagnostics on failure", async (t) => {
	const f = await fixture(t);
	const json = [
		{ Package: "p", Action: "run", Test: "TestP" },
		{ Package: "q", Action: "run", Test: "TestQ" },
		{ Package: "p", Action: "output", Output: "FAIL detail\n" },
		{ Package: "p", Action: "fail" },
		{ Package: "q", Action: "pass" },
	].map((event) => JSON.stringify(event) + "\n").join("");
	const stderr = "compiler diagnostic\n";
	const calls = [];
	let exitCode;
	const summary = await runGoTests({
		root: f.root,
		prepareCache: () => ({ dir: f.root }),
		list(command, args, options) {
			assert.equal(command, "go");
			assert.deepEqual(args, ["list", "-tags=integration", "./..."]);
			assert.equal(options.cwd, path.join(f.root, "backend"));
			assert.equal(options.env.GOCACHE, f.root);
			return { status: 0, stdout: ["p", "jobs", persistence, "new/package", "q", ""].join("\r\n") };
		},
		spawnProcess(command, args) {
			assert.equal(command, "go");
			calls.push(args);
			const fake = fakeProcess({ code: 7, json, stderr });
			process.nextTick(fake.finish);
			return fake.child;
		},
		stdout: f.output,
		stderr: f.errors,
		setExitCode: (code) => { exitCode = code; },
	});
	assert.deepEqual(calls, [[
		...testArgs, persistence, "p", "jobs", "new/package", "q",
	]]);
	assert.equal(exitCode, 7);
	assert.equal(summary.packages.p.status, "fail");
	assert.equal(summary.packages.q.status, "pass");
	assert.equal(f.stdoutText, json);
	assert.equal(f.stderrText, stderr);
	assert.equal(await readFile(path.join(f.root, "build/test-results/go.jsonl"), "utf8"), json);
	assert.equal(await readFile(path.join(f.root, "build/test-results/go.stderr.txt"), "utf8"), stderr);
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
