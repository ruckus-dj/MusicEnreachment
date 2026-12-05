import assert from "node:assert/strict";
import { test } from "node:test";
import { createFixture, ids } from "./server.mjs";

test("fixture provides deterministic paginated data, fault controls and sanitized measurements", async (t) => {
	const server = createFixture();
	await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
	t.after(() => new Promise((resolve) => server.close(resolve)));
	const base = `http://127.0.0.1:${server.address().port}`;
	const get = (path, options) => fetch(base + path, options);
	const config = (mode, target = `release:${ids.release}`, delayMs = 0) =>
		get("/__fixture/config", {
			method: "POST",
			body: JSON.stringify({ mode, target, delayMs }),
		});
	const lookup = (kind, id) => `/ws/2/${kind}/${id}?fmt=json`;
	const release = await (await get(lookup("release", ids.release))).json();
	assert.equal(release.media[0]["track-count"], 3);
	assert.equal(
		(await (await get(lookup("recording", ids.recording[1]))).json()).title,
		"классики",
	);
	assert.equal(
		(await (await get(lookup("artist", ids.artist))).json())["sort-name"],
		"кис-кис",
	);
	assert.equal(
		(await get(lookup("artist", "5b11f4ce-a62d-471e-81fc-a69a8278c7da")))
			.status,
		200,
	);
	const search = await (
		await get("/ws/2/artist/?query=private&limit=1&offset=0", {
			headers: { authorization: "secret" },
		})
	).json();
	assert.equal(search.artists[0].id, ids.artist);
	const browse = await (
		await get(`/ws/2/release?artist=${ids.artist}&offset=1&limit=1`)
	).json();
	assert.equal(browse["release-count"], 1);
	assert.deepEqual(browse.releases, []);
	assert.deepEqual(await (await get("/ws/2/genre/all?offset=0")).json(), {
		"genre-count": 0,
		"genre-offset": 0,
		genres: [],
	});
	await config("same-path");
	const same = await (await get(lookup("release", ids.release))).json();
	const { disambiguation } = same;
	assert.equal(disambiguation, "fixture edition");
	assert.deepEqual(same, { ...release, disambiguation });
	assert.equal(same.media[0]["track-count"], same.media[0].tracks.length);
	assert.equal(same.media[0]["track-offset"], 0);
	for (const [index, track] of same.media[0].tracks.entries()) {
		assert.ok(track.id && track.title && track.number);
		assert.equal(track.position, index + 1);
		assert.equal(track.recording.id, ids.recording[index]);
		assert.ok(track.recording.title);
	}
	const sameBrowse = await (await get(`/ws/2/release?artist=${ids.artist}`)).json();
	assert.equal(sameBrowse.releases[0].disambiguation, disambiguation);
	const sameRecording = await (await get(lookup("recording", ids.recording[0]))).json();
	assert.equal(sameRecording.releases[0].disambiguation, disambiguation);
	await config("changed-path");
	assert.notEqual(
		(await (await get(lookup("release", ids.release))).json()).title,
		release.title,
	);
	for (const mode of ["503", "404"]) {
		await config(mode);
		assert.equal(
			(await get(lookup("release", ids.release))).status,
			Number(mode),
		);
	}
	await config("redirect");
	const redirect = await get(lookup("release", ids.release), {
		redirect: "manual",
	});
	assert.equal(redirect.status, 301);
	assert.equal(
		redirect.headers.get("location"),
		`/ws/2/release/${ids.replacement.release}`,
	);
	assert.equal(
		(await (await get(redirect.headers.get("location"))).json()).id,
		ids.replacement.release,
	);
	for (const mode of [
		"stable",
		"same-path",
		"changed-path",
		"404",
		"redirect",
		"redirect-conflict",
	]) {
		await config(mode, `recording:${ids.recording[1]}`);
		for (const [replacement, index] of [
			[ids.replacement.recording, 2],
			[ids.replacement.recordingFirst, 0],
		]) {
			const original = await (await get(lookup("recording", ids.recording[index]))).json();
			const response = await get(lookup("recording", replacement));
			assert.equal(response.status, 200);
			assert.deepEqual(await response.json(), { ...original, id: replacement });
		}
	}
	await config("redirect", `recording:${ids.recording[2]}`);
	const recordingRedirect = await get(lookup("recording", ids.recording[2]), { redirect: "manual" });
	assert.equal(recordingRedirect.status, 301);
	assert.equal(recordingRedirect.headers.get("location"), `/ws/2/recording/${ids.replacement.recording}`);
	for (const [original, target, title] of [
		[ids.recording[0], ids.replacement.recordingFirst, "счастливый человек"],
		[ids.recording[2], ids.replacement.recording, "спасибо"],
	]) {
		assert.equal((await config("redirect", `recording:${original}`)).status, 200);
		const response = await get(lookup("recording", original), {
			redirect: "manual",
		});
		assert.equal(response.status, 301);
		assert.equal(response.headers.get("location"), `/ws/2/recording/${target}`);
		const destination = await (await get(response.headers.get("location"))).json();
		assert.equal(destination.id, target);
		assert.equal(destination.title, title);
	}
	assert.equal(
		(await config("redirect", `recording:${ids.recording[1]}`)).status,
		400,
	);
	await config("redirect-conflict", `recording:${ids.recording[0]}`);
	const conflict = await get(lookup("recording", ids.recording[0]), {
		redirect: "manual",
	});
	assert.equal(conflict.status, 301);
	assert.equal(
		conflict.headers.get("location"),
		`/ws/2/recording/${ids.recording[1]}`,
	);
	assert.equal((await config("nope")).status, 400);
	const stateText = await (await get("/__fixture/state")).text();
	assert.ok(!stateText.includes("secret") && !stateText.includes("private"));
	const state = JSON.parse(stateText);
	assert.ok(state.counters["release:lookup"] >= 6);
	assert.ok(
		state.events.every((event) => event.status && event.durationMs >= 0),
	);
	await get("/__fixture/reset", { method: "POST" });
	assert.deepEqual((await (await get("/__fixture/state")).json()).events, []);
});
