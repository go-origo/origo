import { createClient } from "./todos";

declare const process: { argv: string[] };

const shown: string[] = [];
const show = (field: string, message: string) => shown.push(`${field}: ${message}`);

const api = createClient({ baseUrl: process.argv[2] ?? "http://localhost:8080" });

async function create(title: string) {
  const res = await api.todos.create({ title });
  if (res.ok) {
    show("id", String(res.data.id));
  } else if (res.error.code === "invalid_input") {
    res.error.errors.forEach((e) => show(e.field, e.message));
  } else if (res.error.code === "list_full") {
    show("title", `The list holds ${res.error.limit} items`);
  }
}

await create("Buy milk");
await create("");
await create("one too many");

const list = await api.todos.list({ query: "a&b", tags: ["x", "y z"], sort: "title" });
if (list.ok) list.data.forEach((todo) => show(todo.title, todo.done_at ?? "not done"));

const gone = await api.todos.delete({ id: 1 });
show("delete", gone.ok ? String(gone.data) : gone.error.code);
const missing = await api.todos.delete({ id: 2 });
if (!missing.ok) show("delete", `${missing.error.status} ${missing.error.code}`);

const want = [
  "id: 1",
  "title: is required",
  "title: The list holds 10 items",
  "a&b+x+y z: not done",
  "delete: undefined",
  "delete: 404 not_found",
];
if (JSON.stringify(shown) !== JSON.stringify(want)) throw new Error(JSON.stringify(shown, null, 2));
