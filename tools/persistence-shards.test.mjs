import assert from "node:assert/strict";
import { test } from "node:test";
import {
	main,
	parseTestList,
	partitionTests,
	run,
	testRunPattern,
} from "./persistence-shards.mjs";

test("persistence tests are split into stable, balanced, disjoint shards", () => {
	const input = [
		"TestDelta",
		"TestAlpha",
		"ExamplePackage",
		"FuzzSeeds",
		"TestCharlie",
	];
	const shards = partitionTests(input);

	assert.deepEqual(shards, [
		["ExamplePackage", "TestAlpha", "TestDelta"],
		["FuzzSeeds", "TestCharlie"],
	]);
	assert.deepEqual(partitionTests(input), shards);
	assert.ok(shards.every((shard) => shard.length > 0));
	assert.ok(Math.abs(shards[0].length - shards[1].length) <= 1);
	assert.deepEqual(shards.flat().sort(), [...input].sort());
	assert.equal(new Set(shards.flat()).size, input.length);

	const pkg = "github.com/ruckus/MusicEnreachment/backend/internal/persistence";
	const jobs = "github.com/ruckus/MusicEnreachment/backend/internal/jobs";
	for (const platform of ["win32", "darwin"]) {
		const flags = [
			"test",
			"-tags=integration",
			"-count=1",
			"-p",
			platform === "win32" ? "1" : "8",
			"-parallel",
			platform === "win32" ? "4" : "8",
			platform === "win32" ? "-timeout=30m" : "-timeout=10m",
		];
		const expected = [
			["list", "-tags=integration", "./..."],
			...(platform === "darwin"
				? [
						["test", "-tags=integration", "-count=1", "-p", "8", "-parallel", "2", "-timeout=10m", jobs],
						[...flags, "other", "integrationOnly"],
					]
				: [[...flags, "other", jobs, "integrationOnly"]]),
			[...flags, "-list=.", pkg],
			...shards.map((names) => [...flags, "-run", testRunPattern(names), pkg]),
		];
		const suites = expected.flatMap((args, index) =>
			args[0] === "test" && !args.includes("-list=.") ? [index] : [],
		);
		for (const failedCall of [-1, ...suites]) {
			const calls = [];
			const status = main((command, args, options) => {
				assert.equal(command, "go");
				assert.equal(options.env ?? process.env, process.env);
				const index = calls.push(args) - 1;
				const stdout = index === 0
					? `other\r\n${pkg}\r\n${jobs}\r\nintegrationOnly\r\n`
					: args.includes("-list=.") ? input.join("\r\n") : null;
				return { status: index === failedCall ? 7 : 0, stdout };
			}, platform);
			assert.deepEqual(calls, expected);
			assert.equal(status, failedCall === -1 ? 0 : 7);
		}
	}
});

test("shard run patterns anchor and escape every selected top-level name", () => {
	const pattern = testRunPattern(["TestA.B+", "ExamplePackage_Name"]);
	const exact = new RegExp(pattern);

	assert.equal(pattern, "^(TestA\\.B\\+|ExamplePackage_Name)$");
	assert.ok(exact.test("TestA.B+"));
	assert.ok(exact.test("ExamplePackage_Name"));
	assert.ok(!exact.test("TestA.B+Subtest"));
	assert.ok(!exact.test("TestA.B"));
});

test("invalid, duplicate, and empty shard selections fail instead of dropping tests", () => {
	assert.throws(() => partitionTests(["TestOnly"]), /at least 2/);
	assert.throws(() => partitionTests(["TestOne", "TestOne"]), /duplicate/);
	assert.throws(() => partitionTests(["TestOne", "Helper"]), /invalid/);
	assert.throws(() => testRunPattern([]), /empty shard/);
});

test("bare Test, Example, and Fuzz names are valid top-level tests", () => {
	const shards = partitionTests(["Test", "Example", "Fuzz"]);
	assert.deepEqual(shards.flat().sort(), ["Example", "Fuzz", "Test"]);
	assert.equal(testRunPattern(["Test", "Example"]), "^(Test|Example)$");
});

test("test lists ignore status lines but reject malformed prefix output", () => {
	assert.deepEqual(
		parseTestList(
			"TestAlpha\r\nExamplePackage\r\nFuzzSeeds\r\nok  example/package\r\nPASS\r\n",
		),
		["TestAlpha", "ExamplePackage", "FuzzSeeds"],
	);
	assert.deepEqual(parseTestList("Test\nExample\nFuzz\n"), [
		"Test",
		"Example",
		"Fuzz",
	]);
	assert.throws(() => parseTestList("Test output\n"), /invalid top-level/);
	assert.throws(() => parseTestList("Test-Name\n"), /invalid top-level/);
	assert.throws(() => parseTestList("ok  example/package\n"), /no tests/);
});

test("test lists accept whole Go identifiers, including Unicode names", () => {
	assert.deepEqual(
		parseTestList("TestПривет\nExample日本\nFuzz_ñ\nTest_123\n"),
		["TestПривет", "Example日本", "Fuzz_ñ", "Test_123"],
	);
	assert.throws(() => partitionTests(["TestПривет", "Helper日本"]), /invalid/);
});

test("captured subprocess failures emit stdout and stderr before exit", () => {
	let stdout = "";
	let stderr = "";
	let exitCode;
	run(
		process.execPath,
		[
			"-e",
			"process.stdout.write('child stdout\\n'); process.stderr.write('child stderr\\n'); process.exit(7);",
		],
		{
			capture: true,
			writeStdout: (text) => {
				stdout += text;
			},
			writeStderr: (text) => {
				stderr += text;
			},
			exit: (code) => {
				exitCode = code;
			},
		},
	);

	assert.equal(exitCode, 7);
	assert.match(stdout, /child stdout/);
	assert.match(stderr, /child stderr/);
});
