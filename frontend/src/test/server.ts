import { cleanup } from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { setupServer } from "msw/node";
import { afterAll, afterEach, beforeAll } from "vitest";
import type {
  BackgroundLoadSettings,
  OperationsPipelineBody,
  SetupStateBody,
  SourceArtifactCleanupCandidatesBody,
} from "../api/generated/client.schemas";

// Baseline handlers live on the shared server so resetHandlers() restores them
// after every test. Suites that need other behavior call server.use(...), which
// takes priority for that test only.
const defaultSettings: SetupStateBody = {
  completed: true,
  musicbrainz_configuration_identity: "",
  genre_catalog: { ready: true, status: "ready", count: 0 },
  platform: {
    diagnostic: false,
    goos: "linux",
    goarch: "amd64",
    supported: true,
  },
  settings: {
    tools_directory: "",
    output_directory: "",
    work_directory: "",
    publication_format: "mka",
    publication_path_template: "{ALBUM_NAME}",
    publication_remove_sources: false,
    publication_auto_complete_albums: false,
    musicbrainz_mode: "public",
    musicbrainz_base_url: "",
    musicbrainz_self_hosted_throttle: false,
    musicbrainz_self_hosted_delay_seconds: 0.5,
    lrclib_enabled: true,
    sha256_enabled: true,
    log_level: "info",
    source_file_concurrency: 4,
    matching_pair_threshold: 0.7,
    has_acoustid_application_key: false,
    has_github_token: false,
  },
  configuration_health: { healthy: true, problems: [] },
};

const defaultHandlers = [
  // Library surfaces resolve the accepted MusicBrainz website base lazily.
  http.get("/api/settings", () => HttpResponse.json(defaultSettings)),
  http.get("/api/settings/background-load", () =>
    HttpResponse.json<BackgroundLoadSettings>({
      queue_workers: {
        "source-scan": 1,
        "matching-local": 1,
        "publication-preparation": 2,
        "publication-assets": 1,
        "library-artist-photo": 2,
        "library-release-covers": 1,
        "provider-acoustid": 1,
      },
      subprocess_limit: 4,
      musicbrainz_self_hosted_concurrency: 4,
    }),
  ),
  http.get("/api/operations/pipeline", () =>
    HttpResponse.json<OperationsPipelineBody>({
      pools: [],
      subprocesses: { busy: 0, limit: 4 },
      runs: [],
    }),
  ),
  // SourcesScreen mounts SourceArtifactCleanupPanel, which reads candidates on
  // first render; the empty baseline keeps unrelated tests off the error path.
  http.get("/api/source-analysis/artifacts/cleanup", () =>
    HttpResponse.json<SourceArtifactCleanupCandidatesBody>({
      candidates: [],
      count: 0,
    }),
  ),
];

export const server = setupServer(...defaultHandlers);

beforeAll(() => server.listen({ onUnhandledRequest: "error" }));
afterEach(() => {
  cleanup();
  server.resetHandlers();
  server.events.removeAllListeners();
});
afterAll(() => server.close());

// Arm before the action and fail promptly if the matching response never arrives.
export function nextResponse(pathname?: string, method?: string) {
  return new Promise<{ request: Request; response: Response }>(
    (resolve, reject) => {
      const listener = ({
        request,
        response,
      }: {
        request: Request;
        response: Response;
      }) => {
        if (
          (pathname !== undefined &&
            new URL(request.url).pathname !== pathname) ||
          (method !== undefined && request.method !== method)
        )
          return;
        clearTimeout(timeout);
        server.events.removeListener("response:mocked", listener);
        resolve({
          request: request.bodyUsed ? request : request.clone(),
          response: response.clone(),
        });
      };
      const timeout = setTimeout(() => {
        server.events.removeListener("response:mocked", listener);
        reject(
          new Error(
            `Missing mocked response${method ? ` for ${method}` : ""}${pathname ? ` ${pathname}` : ""}`,
          ),
        );
      }, 3000);
      server.events.on("response:mocked", listener);
    },
  );
}
