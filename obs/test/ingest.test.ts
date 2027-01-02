import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { registerHooks } from "node:module";
import test from "node:test";
import { fixtureEnv, signedAssertion } from "./fixture-auth.ts";

// The Worker entry point extends a class from the Workers runtime, which Node
// does not provide. Only the base class is needed to load the module.
registerHooks({
  resolve(specifier, context, nextResolve) {
    if (specifier === "cloudflare:workers") {
      return {
        url: "data:text/javascript,export class DurableObject {}",
        format: "module",
        shortCircuit: true,
      };
    }
    return nextResolve(specifier, context);
  },
});
// Static imports resolve before the hook above is registered, so this one must
// be dynamic.
const { default: worker } = await import("../src/index.ts");

const PROJECT = "github.com/example/project";
const API = "https://localhost/api/v1/observability";

type Json = Record<string, unknown>;
type ProjectReply = () => Response;

function canonical(value: unknown): string {
  return JSON.stringify(value, (_key, item: unknown) =>
    typeof item === "object" && item !== null && !Array.isArray(item)
      ? Object.fromEntries(Object.entries(item).sort(([a], [b]) => (a < b ? -1 : 1)))
      : item,
  );
}

function checkpoint(taskId: string): Json {
  const event = {
    kind: "iteration.checkpointed",
    occurred_at: "2026-07-20T12:00:00Z",
    plan_id: "plan-a",
    task_id: taskId,
    iteration: 1,
    payload: {
      schema_version: 2,
      iteration: 1,
      date: "2026-07-20",
      wave: "plan-a",
      task_id: taskId,
      impl: {},
      verifiers: [],
      review: {},
    },
    score_sidecar: null,
  };
  return {
    ...event,
    schema_hash: createHash("sha256").update(canonical(event)).digest("hex"),
  };
}

function envelope(events: unknown[], overrides: Json = {}): Json {
  return {
    schema_version: 1,
    project_id: PROJECT,
    client: { da_version: "test", host_os: "linux", agent_runtime: "test" },
    events,
    ...overrides,
  };
}

// projectEnv stands in for the project Durable Object, replying per task and
// recording which tasks reached storage.
function projectEnv(replies: Record<string, ProjectReply>) {
  const stored: string[] = [];
  const paths: string[] = [];
  const env = {
    ...fixtureEnv,
    OBS_PROJECT_ID: PROJECT,
    PROJECT_DO: {
      idFromName: (name: string) => name,
      get: (id: string) => ({
        fetch: async (input: string | Request, init?: RequestInit) => {
          assert.equal(id, PROJECT);
          const request = new Request(input, init);
          paths.push(new URL(request.url).pathname);
          if (request.method === "GET") {
            return new Response("events");
          }
          const { event } = (await request.json()) as { event: { task_id: string } };
          stored.push(event.task_id);
          return replies[event.task_id]();
        },
      }),
    },
  };
  return { env: env as unknown as Env, stored, paths };
}

async function send(env: Env, path: string, init: RequestInit = {}): Promise<Response> {
  const headers = { "Cf-Access-Jwt-Assertion": await signedAssertion() };
  return worker.fetch(new Request(`${API}${path}`, { ...init, headers }), env);
}

async function ingest(env: Env, body: unknown): Promise<Json> {
  const response = await send(env, "/ingest", { method: "POST", body: JSON.stringify(body) });
  assert.equal(response.status, 200);
  return (await response.json()) as Json;
}

function rejectionSummary(result: Json): unknown[] {
  return (result.rejected as Json[]).map(({ index, code, retryable }) => [index, code, retryable]);
}

const reply = (status: string) => () => Response.json({ status });

test("a mixed batch reports every event's outcome at its own index", async () => {
  const { env, stored } = projectEnv({
    fresh: reply("accepted"),
    repeat: reply("deduped"),
    orphan: reply("invalid_event"),
    outage: () => new Response(null, { status: 503 }),
    garbled: reply("unexpected"),
    last: reply("accepted"),
  });

  const result = await ingest(
    env,
    envelope([
      checkpoint("fresh"),
      { ...checkpoint("unknown"), kind: "iteration.unknown" },
      { ...checkpoint("malformed"), iteration: 0 },
      { ...checkpoint("tampered"), schema_hash: "0".repeat(64) },
      checkpoint("repeat"),
      checkpoint("orphan"),
      checkpoint("outage"),
      checkpoint("garbled"),
      checkpoint("last"),
    ]),
  );

  assert.equal(result.accepted, 2);
  assert.equal(result.deduped, 1);
  assert.deepEqual(rejectionSummary(result), [
    [1, "unsupported_kind", false],
    [2, "invalid_event", false],
    [3, "invalid_event", false],
    [5, "invalid_event", false],
    [6, "storage_unavailable", true],
    [7, "storage_unavailable", true],
  ]);
  assert.deepEqual(stored, ["fresh", "repeat", "orphan", "outage", "garbled", "last"]);
});

for (const { name, overrides, code } of [
  { name: "another project", overrides: { project_id: "github.com/other/repo" }, code: "foreign_project" },
  { name: "a newer schema", overrides: { schema_version: 2 }, code: "unsupported_schema" },
]) {
  test(`events from ${name} never reach storage`, async () => {
    const { env, stored } = projectEnv({});
    const result = await ingest(env, envelope([checkpoint("fresh")], overrides));
    assert.deepEqual([result.accepted, result.deduped], [0, 0]);
    assert.deepEqual(rejectionSummary(result), [[0, code, false]]);
    assert.deepEqual(stored, []);
  });
}

test("a malformed request body is rejected as a whole", async () => {
  const { env, stored } = projectEnv({});
  for (const [body, message] of [
    ["{", "request body must be valid JSON"],
    [JSON.stringify({ events: [] }), "request body does not match the ingest envelope"],
  ]) {
    const response = await send(env, "/ingest", { method: "POST", body });
    assert.equal(response.status, 400);
    assert.deepEqual(await response.json(), { error: { code: "invalid_envelope", message } });
  }
  assert.deepEqual(stored, []);
});

test("the live event stream is served by the project's Durable Object", async () => {
  const { env, paths } = projectEnv({});
  const response = await send(env, "/events");
  assert.equal(await response.text(), "events");
  assert.deepEqual(paths, ["/events"]);
});
