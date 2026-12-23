import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import test from "node:test";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const downloads = path.join(root, "test_stand", "data", "downloads");

function contains(parent, child) {
	const relative = path.relative(parent, child);
	return relative === "" || (!relative.startsWith(`..${path.sep}`) && relative !== ".." && !path.isAbsolute(relative));
}

function downloadsMount(config) {
	const appMounts = config.services?.app?.volumes ?? [];
	const mount = appMounts.find((volume) => volume.target === "/downloads");
	assert.ok(mount, "app must mount /downloads");
	return mount;
}

function checkDownloadsMounts(config, source, control) {
	const mount = downloadsMount(config);
	assert.equal(mount.type, "bind");
	assert.equal(path.resolve(mount.source), source);
	assert.equal(mount.read_only, true, "/downloads must be read-only");
	// Compose 2.38 omits false from JSON. Only accept that omission if
	// flipping an explicit false in the input changes this very mount.
	if (mount.bind?.create_host_path === undefined && control) {
		const changed = downloadsMount(control);
		assert.equal(changed.source, mount.source);
		assert.equal(changed.bind?.create_host_path, true);
	} else {
		assert.equal(mount.bind?.create_host_path, false, "missing source must not be created");
	}

	for (const [service, definition] of Object.entries(config.services ?? {})) {
		for (const volume of definition.volumes ?? []) {
			if (service === "app" && contains("/downloads", volume.target)) {
				assert.equal(volume.read_only, true, `writable mount masks ${volume.target}`);
			}
			if (volume.type !== "bind") continue;
			const bindSource = path.resolve(volume.source);
			if (contains(bindSource, source) || contains(source, bindSource)) {
				assert.equal(volume.read_only, true, `${service} has a writable bind overlapping downloads`);
			}
		}
	}
}

function renderCompose(input) {
	return JSON.parse(execFileSync("docker", ["compose", "-f", "-", "config", "--format", "json"], {
		cwd: path.join(root, "test_stand"),
		encoding: "utf8",
		input,
		stdio: ["pipe", "pipe", "pipe"],
	}));
}

test("stand compose protects the downloads bind", (t) => {
	const input = readFileSync(path.join(root, "test_stand", "compose.yaml"), "utf8");
	const control = input.replace(/^([ \t]+create_host_path:\s*)false\b/gm, "$1true");
	assert.notEqual(control, input, "require an explicit create_host_path: false");
	try {
		checkDownloadsMounts(renderCompose(input), downloads, renderCompose(control));
	} catch (error) {
		if (error.code === "ENOENT") return t.skip("docker compose is unavailable");
		throw error;
	}
});

test("downloads invariant rejects writable aliases and missing protections", () => {
	const protectedMount = {
		type: "bind", source: downloads, target: "/downloads",
		read_only: true, bind: { create_host_path: false },
	};
	const config = () => ({ services: { app: { volumes: [structuredClone(protectedMount)] } } });
	checkDownloadsMounts(config(), downloads);
	const omitted = config();
	delete omitted.services.app.volumes[0].bind.create_host_path;
	const control = config();
	control.services.app.volumes[0].bind.create_host_path = true;
	checkDownloadsMounts(omitted, downloads, control);
	assert.throws(() => checkDownloadsMounts(omitted, downloads, omitted));
	assert.throws(() => checkDownloadsMounts(control, downloads, control));
	for (const mutate of [
		(c) => { c.services.app.volumes[0].read_only = false; },
		(c) => { delete c.services.app.volumes[0].bind.create_host_path; },
		(c) => { c.services.app.volumes = []; },
		(c) => { c.services.other = { volumes: [{ type: "bind", source: path.dirname(downloads), target: "/alias" }] }; },
		(c) => { c.services.other = { volumes: [{ type: "bind", source: path.join(downloads, "child"), target: "/alias" }] }; },
		(c) => { c.services.app.volumes.push({ type: "bind", source: "/unrelated", target: "/downloads/child" }); },
		(c) => { c.services.app.volumes.push({ type: "volume", source: "other", target: "/downloads/child" }); },
	]) {
		const candidate = config();
		mutate(candidate);
		assert.throws(() => checkDownloadsMounts(candidate, downloads));
	}
});
