import { createClient, type ClientOptions, type ShapesPutError } from "./shapes";

declare const process: { argv: string[] };

const baseUrl = process.argv[2] ?? "http://localhost:8080";

function equal(what: string, got: unknown, want: unknown) {
  if (JSON.stringify(got) !== JSON.stringify(want)) {
    throw new Error(`${what}: got ${JSON.stringify(got)}, want ${JSON.stringify(want)}`);
  }
}

// The options reach fetch, and the headers may change between calls.
const sent: RequestInit[] = [];
const urls: string[] = [];
const headers = new Headers({ "X-Trace": "of the client" });
const options: ClientOptions = {
  baseUrl: baseUrl + "/",
  headers,
  fetch: (url, init) => {
    urls.push(url);
    sent.push(init);
    return fetch(url, init);
  },
};
const { shapes, "health-check": health } = createClient(options);

const echo = await shapes.put({ id: "a/b {x} ü", size: 20, key: "k", note: null, wait: "1m30s", tags: "x" });
equal("echo", echo, {
  ok: true,
  data: { ID: "a/b {x} ü", Key: "k", Trace: "of the client", Session: "", Tags: ["x"], Size: 20, Note: "null", Wait: "1m30s" },
});
equal("url", urls[0], `${baseUrl}/things/a%2Fb%20%7Bx%7D%20%C3%BC?page_size=20`);
equal("credentials", sent[0]?.credentials, "include");
headers.set("X-Trace", "changed");
const changed = await shapes.put({ id: "a", key: "k" });
equal("changed", changed.ok && [changed.data.Trace, changed.data.Note], ["changed", "absent"]);
const own = await shapes.put({ id: "a", key: "k", "X-Trace": "of the call" });
equal("header", own.ok && own.data.Trace, "of the call");

// Declared errors, by code.
async function fail(id: string): Promise<unknown> {
  const res = await shapes.put({ id, key: "k" });
  if (res.ok) return "ok";
  const error: ShapesPutError = res.error;
  switch (error.code) {
    case "locked":
      return [error.status, error.by.secret, error.until];
    case "broke":
    case "internal":
      return [error.status, error.code, error.detail];
    case "invalid_input":
      return error.errors;
    default:
      return error;
  }
}
equal("locked", await fail("locked"), [409, "ada", null]);
equal("broke", await fail("broke"), [403, "broke", "broke"]);
equal("internal", await fail("bug"), [500, "internal", "internal error"]);

// A path that would reach another route is not sent.
const before = urls.length;
equal("empty path", await fail(""), [{ field: "id", message: "is required" }]);
equal("dots", await fail(".."), [{ field: "id", message: "can't be . or .., which change the path" }]);
for (const path of ["a//b", "/etc/x"]) {
  const res = await shapes.download({ path });
  equal(path, !res.ok && res.error.code === "invalid_input" && res.error.errors, [
    { field: "path", message: "can't start with / or hold //, which change the path" },
  ]);
}
equal("no request", urls.length, before);

const page = await shapes.delete();
equal("page", page.ok && [page.data.next, page.data.items[0]?.["full name"], page.data.items[0]?.children], [null, "a", []]);
const thing = page.ok ? page.data.items[0] : undefined;
equal("null elements", [thing?.maybe, thing?.seen["b"]?.n], [[null], undefined]);
const newest = await shapes.newest();
equal("null result", newest.ok && [newest.data, newest.data?.at], [null, undefined]);
equal("inherited name", [await shapes.built(), await shapes.built({ constructor: "x" })], [
  { ok: true, data: "" },
  { ok: true, data: "x" },
]);
const file = await shapes.download({ path: "a b/c.csv" });
equal("file", file.ok && [file.data.type, await file.data.text()], ["text/csv", "a b/c.csv"]);
equal("204", await shapes.changes(), { ok: true });
equal("literal", await health(), { ok: true, data: "ok" });

// Streams: every item, a failure after an item, and one before the first.
async function watch(api: ReturnType<typeof createClient>, n: number) {
  const got: unknown[] = [];
  for await (const res of api.shapes.watch({ n })) got.push(res.ok ? res.data.n : [res.error.status, res.error.code]);
  return got;
}
const api = createClient({ baseUrl });
equal("stream", await watch(api, 3), [0, 1, 2]);
equal("stream failure", await watch(api, -1), [0, [403, "broke"]]);
equal("stream input", await watch(api, 101), [[400, "invalid_input"]]);
for await (const res of api.shapes.watch({ n: 100 })) {
  if (res.ok && res.data.n === 5) break; // the server waits for this
}
const aborted = new AbortController();
const last: unknown[] = [];
for await (const res of api.shapes.watch({ n: 100 }, { signal: aborted.signal })) {
  if (res.ok && res.data.n === 99) aborted.abort();
  last.push(res.ok || res.error.code);
}
equal("abort", last.slice(-2), [true, "network"]);

// What does not come from the API is the error "network".
const proxy = createClient({ baseUrl: `${baseUrl}/proxy` });
const bad = await proxy.shapes.changes();
equal("proxy", !bad.ok && [bad.error.status, bad.error.code], [502, "network"]);
equal("proxy stream", await watch(proxy, 1), [[502, "network"]]);
equal("cut stream", await watch(createClient({ baseUrl: `${baseUrl}/cut` }), 1), [0, [200, "network"]]);
const down = await createClient({ baseUrl: "http://127.0.0.1:1" }).shapes.changes();
equal("down", !down.ok && [down.error.status, down.error.code], [0, "network"]);
