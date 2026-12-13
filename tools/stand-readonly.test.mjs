import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import path from "node:path";
import { fileURLToPath } from "node:url";
import test from "node:test";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const downloads = path.join(root, "test_stand", "data", "downloads");

function contains(parent, child) {
	const relative = path.relative(parent, child);
	return relative === "" || (!relative.startsWith(`..${path.sep}`) && relative !== ".." && !path.isAbsolute(relative));
}

function checkDownloadsMounts(config, source) {
	const appMounts = config.services?.app?.volumes ?? [];
	const mount = appMounts.find((volume) => volume.target === "/downloads");
	assert.ok(mount, "app must mount /downloads");
	assert.equal(mount.type, "bind");
	assert.equal(path.resolve(mount.source), source);
	assert.equal(mount.read_only, true, "/downloads must be read-only");
	assert.equal(mount.bind?.create_host_path, false, "missing source must not be created");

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

test("stand compose protects the downloads bind", (t) => {
	let output;
	try {
		output = execFileSync("docker", ["compose", "-f", "test_stand/compose.yaml", "config", "--format", "json"], {
			cwd: root,
			encoding: "utf8",
			stdio: ["ignore", "pipe", "pipe"],
		});
	} catch (error) {
		if (error.code === "ENOENT") return t.skip("docker compose is unavailable");
		throw error;
	}
	checkDownloadsMounts(JSON.parse(output), downloads);
});

test("downloads invariant rejects writable aliases and missing protections", () => {
	const protectedMount = {
		type: "bind", source: downloads, target: "/downloads",
		read_only: true, bind: { create_host_path: false },
	};
	const config = () => ({ services: { app: { volumes: [structuredClone(protectedMount)] } } });
	checkDownloadsMounts(config(), downloads);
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
