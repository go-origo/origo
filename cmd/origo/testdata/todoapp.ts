// Calls examples/todoapp with its generated client, ./api.
import { createClient } from "./api";

declare const process: { argv: string[] };

function equal(what: string, got: unknown, want: unknown) {
  if (JSON.stringify(got) !== JSON.stringify(want)) {
    throw new Error(`${what}: got ${JSON.stringify(got)}, want ${JSON.stringify(want)}`);
  }
}

const baseUrl = process.argv[2] ?? "http://127.0.0.1:8080";
const api = createClient({ baseUrl, headers: { Authorization: "ada" } });

const milk = await api.todos.create({ title: "Buy milk" });
equal("success", milk, { ok: true, data: { id: 1, title: "Buy milk", by: "ada" } });
await api.todos.create({ title: "Buy tea" });

const taken = await api.todos.create({ title: "Buy milk" });
if (taken.ok || taken.error.code !== "title_taken") throw new Error("want title_taken");
equal("declared error", [taken.error.status, taken.error.name], [409, "Buy milk"]);

const empty = await api.todos.create({ title: "" });
if (empty.ok || empty.error.code !== "invalid_input") throw new Error("want invalid_input");
equal("validation error", empty.error.errors, [{ field: "title", message: "is required" }]);

const streamed: string[] = [];
for await (const res of api.todos.stream()) {
  if (!res.ok) throw new Error(res.error.detail);
  streamed.push(res.data.title);
}
equal("stream", streamed, ["Buy milk", "Buy tea"]);

const anonymous = await createClient({ baseUrl }).todos.create({ title: "x" });
equal("no user", !anonymous.ok && anonymous.error.status, 401);
