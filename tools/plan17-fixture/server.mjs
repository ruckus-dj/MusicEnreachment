// Test-only, in-memory MusicBrainz subset. Never reads the music library.
import http from "node:http";
import { pathToFileURL } from "node:url";

export const ids = {
	artist: "11111111-1111-4111-8111-111111111111",
	release: "22222222-2222-4222-8222-222222222222",
	recording: [1, 2, 3].map((n) => `33333333-3333-4333-8333-33333333333${n}`),
	replacement: {
		artist: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		release: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		recording: "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		recordingFirst: "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
	},
};
const titles = ["счастливый человек", "классики", "спасибо"];
const lengths = [181542, 198822, 225310];
const modes = [
	"stable",
	"same-path",
	"changed-path",
	"503",
	"404",
	"redirect",
	"redirect-conflict",
];

function data(mode) {
	const artist = {
		id: ids.artist,
		name: "кис-кис",
		"sort-name": "кис-кис",
		genres: [],
		relations: [],
	};
	const credit = [
		{
			name: artist.name,
			artist: {
				id: artist.id,
				name: artist.name,
				"sort-name": artist["sort-name"],
			},
			joinphrase: "",
		},
	];
	const release = {
		id: ids.release,
		title: mode === "changed-path" ? "классики (fixture renamed)" : "классики",
		disambiguation: mode === "same-path" ? "fixture edition" : "",
		date: "2025-09-29",
		status: "Official",
		country: "RU",
		"artist-credit": credit,
		"release-group": {
			id: "44444444-4444-4444-8444-444444444444",
			title: "классики",
			"primary-type": "Single",
		},
		genres: [],
		"label-info": [],
		relations: [],
	};
	const recordings = titles.map((title, i) => ({
		id: ids.recording[i],
		title,
		length: lengths[i],
		"artist-credit": credit,
		genres: [],
		relations: [],
		releases: [{ ...release }],
	}));
	release.media = [
		{
			position: 1,
			format: "Digital Media",
			"track-count": 3,
			"track-offset": 0,
			tracks: recordings.map((recording, i) => ({
				id: `66666666-6666-4666-8666-66666666666${i + 1}`,
				position: i + 1,
				number: `${i + 1}`,
				title: recording.title,
				length: recording.length,
				"artist-credit": credit,
				recording: {
					id: recording.id,
					title: recording.title,
					length: recording.length,
					"artist-credit": credit,
				},
			})),
		},
	];
	return { artist, release, recordings };
}

export function createFixture() {
	let settings = {
		mode: "stable",
		target: `release:${ids.release}`,
		delayMs: 0,
	};
	const events = [];
	const server = http.createServer((req, res) => {
		const started = Date.now();
		const url = new URL(req.url, "http://fixture.invalid");
		const send = (status, body, extra = {}) => {
			res.writeHead(status, {
				"content-type": "application/json; charset=utf-8",
				"cache-control": "no-store",
				...extra,
			});
			res.end(JSON.stringify(body));
		};
		if (url.pathname === "/__fixture/state" && req.method === "GET") {
			const counters = {};
			for (const event of events)
				counters[event.category] = (counters[event.category] || 0) + 1;
			return send(200, { settings, counters, events });
		}
		if (url.pathname === "/__fixture/reset" && req.method === "POST") {
			events.length = 0;
			return send(200, { ok: true });
		}
		if (url.pathname === "/__fixture/config" && req.method === "POST") {
			let body = "";
			req.on("data", (chunk) => {
				body += chunk;
				if (body.length > 4096) req.destroy();
			});
			req.on("end", () => {
				try {
					const next = JSON.parse(body);
					const targets = [
						`artist:${ids.artist}`,
						`release:${ids.release}`,
						...ids.recording.map((id) => `recording:${id}`),
					];
					if (
						!modes.includes(next.mode) ||
						!targets.includes(next.target) ||
						(next.mode === "redirect-conflict" &&
							!next.target.startsWith("recording:")) ||
						(next.mode === "redirect" &&
							next.target === `recording:${ids.recording[1]}`) ||
						!Number.isInteger(next.delayMs) ||
						next.delayMs < 0 ||
						next.delayMs > 30000
					)
						throw new Error("invalid");
					settings = {
						mode: next.mode,
						target: next.target,
						delayMs: next.delayMs,
					};
					send(200, { settings });
				} catch {
					send(400, { error: "invalid configuration" });
				}
			});
			return;
		}
		const match =
			/^\/ws\/2\/(artist|release|recording)(?:\/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}))?\/?$/.exec(
				url.pathname,
			);
		const isGenre = url.pathname === "/ws/2/genre/all";
		const kind = match?.[1];
		const id = match?.[2];
		const category = isGenre
			? "genre"
			: match
				? `${kind}:${id ? "lookup" : url.searchParams.has("artist") ? "browse" : "search"}`
				: "other";
		const current = { ...settings };
		const event = {
			category,
			entity:
				id &&
				[
					ids.artist,
					ids.release,
					...ids.recording,
					...Object.values(ids.replacement),
					"5b11f4ce-a62d-471e-81fc-a69a8278c7da",
				].includes(id)
					? id
					: null,
			startedAt: new Date(started).toISOString(),
			status: 0,
			durationMs: 0,
		};
		events.push(event);
		const respond = () => {
			let status = 200,
				body = {},
				headers = {};
			const affected = id && `${kind}:${id}` === current.target;
			const snapshot = data(
				["same-path", "changed-path"].includes(current.mode)
					? current.mode
					: "stable",
			);
			if (req.method !== "GET" || (!match && !isGenre)) status = 404;
			else if (current.mode === "503") status = 503;
			else if (affected && current.mode === "404") status = 404;
			else if (
				affected &&
				(current.mode === "redirect" || current.mode === "redirect-conflict")
			) {
				status = 301;
				const replacement =
					current.mode === "redirect-conflict"
						? ids.recording.find((other) => other !== id)
						: id === ids.recording[0]
							? ids.replacement.recordingFirst
							: ids.replacement[kind];
				headers.location = `/ws/2/${kind}/${replacement}`;
			} else if (isGenre)
				body = {
					"genre-count": 0,
					"genre-offset": Number(url.searchParams.get("offset") || 0),
					genres: [],
				};
			else if (id) {
				const source =
					kind === "artist"
						? snapshot.artist
						: kind === "release"
							? snapshot.release
							: snapshot.recordings.find((r) => r.id === id) ||
								snapshot.recordings[id === ids.replacement.recording ? 2 : 0];
				if (kind === "artist" && id === "5b11f4ce-a62d-471e-81fc-a69a8278c7da")
					body = {
						id,
						name: "Connectivity probe",
						"sort-name": "Connectivity probe",
					};
				else if (
					id === ids[kind] ||
					(kind === "recording" && ids.recording.includes(id)) ||
					(kind === "recording" && id === ids.replacement.recordingFirst) ||
					id === ids.replacement[kind]
				)
					body = { ...source, id };
				else status = 404;
			} else {
				const offset = Number(url.searchParams.get("offset") || 0),
					limit = Number(url.searchParams.get("limit") || 25);
				const browse = kind === "release" && url.searchParams.has("artist");
				const items =
					browse && url.searchParams.get("artist") !== ids.artist
						? []
						: kind === "artist"
							? [snapshot.artist]
							: kind === "release"
								? [snapshot.release]
								: snapshot.recordings;
				const page = items.slice(offset, offset + limit);
				body = browse
					? {
							"release-count": items.length,
							"release-offset": offset,
							releases: page,
						}
					: {
							created: "2025-09-29T00:00:00.000Z",
							count: items.length,
							offset,
							[`${kind}s`]: page.map((item) => ({ ...item, score: 100 })),
						};
			}
			event.status = status;
			event.durationMs = Date.now() - started;
			send(status, body, headers);
		};
		if (current.delayMs) setTimeout(respond, current.delayMs);
		else respond();
	});
	return server;
}

if (
	process.argv[1] &&
	import.meta.url === pathToFileURL(process.argv[1]).href
) {
	createFixture().listen(8788, "0.0.0.0", () =>
		console.log("plan17 fixture listening on 8788"),
	);
}
