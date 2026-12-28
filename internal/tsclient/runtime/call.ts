
async function call<T, E>(
  client: ClientOptions,
  method: string,
  path: string,
  fields: Fields,
  returns: "json" | "file" | "nothing",
  input: object | undefined,
  options: CallOptions | undefined,
): Promise<Result<T, E>> {
  const sent = await request(client, method, path, fields, input, options);
  if (!sent.ok) return { ok: false, error: sent.error as E };
  try {
    if (returns === "file") return { ok: true, data: (await sent.data.blob()) as T };
    const text = await sent.data.text();
    return { ok: true, data: (returns === "nothing" || text === "" ? undefined : JSON.parse(text)) as T };
  } catch (cause) {
    return { ok: false, error: network(cause, sent.data.status) as E };
  }
}
