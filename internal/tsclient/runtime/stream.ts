
/** Reads Server-Sent Events. The request starts with the loop, and leaving the loop ends it. */
async function* stream<T, E>(
  client: ClientOptions,
  method: string,
  path: string,
  fields: Fields,
  input: object | undefined,
  options: CallOptions | undefined,
): AsyncGenerator<Result<T, E>, void, undefined> {
  const sent = await request(client, method, path, fields, input, options);
  if (!sent.ok) {
    yield { ok: false, error: sent.error as E };
    return;
  }
  const reader = sent.data.body?.getReader();
  const decoder = new TextDecoder();
  let pending = "";
  let event = "";
  let data = "";
  try {
    for (;;) {
      const chunk = await reader?.read();
      if (!chunk || chunk.done) throw new Error("the stream ended early");
      const lines = (pending + decoder.decode(chunk.value, { stream: true })).split("\n");
      pending = lines.pop() ?? "";
      for (const line of lines) {
        if (line.startsWith("event: ")) event = line.slice(7);
        else if (line.startsWith("data: ")) data = line.slice(6);
        if (line !== "") continue;
        if (event === "done") return;
        if (event === "item") yield { ok: true, data: JSON.parse(data) as T };
        if (event === "error") {
          yield { ok: false, error: problem(sent.data.status, data) as E };
          return;
        }
        event = "";
      }
    }
  } catch (cause) {
    yield { ok: false, error: network(cause, sent.data.status) as E };
  } finally {
    await reader?.cancel().catch(() => undefined);
  }
}
