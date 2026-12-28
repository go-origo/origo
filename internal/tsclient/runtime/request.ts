
type Fields = Record<string, string>;

/** Sends one request. Fields maps an input field to its place, such as "body" or "query=q". */
async function request(
  client: ClientOptions,
  method: string,
  path: string,
  fields: Fields,
  input: object | undefined,
  options: CallOptions | undefined,
): Promise<Result<Response, unknown>> {
  try {
    const values = new Map<string, unknown>(Object.entries(input ?? {}));
    const headers = new Headers(client.headers);
    const query = new URLSearchParams();
    const invalid: InvalidInput["errors"] = [];
    let body: [string, unknown][] | undefined;
    let url = path;
    for (const [field, place] of Object.entries(fields)) {
      const [from, name = field] = place.split("=");
      const value = values.get(field);
      if (from === "path") {
        const rest = `{${name}...}`;
        const segments = path.includes(rest) ? String(value ?? "").split("/") : [String(value ?? "")];
        if (segments.length === 1 && segments[0] === "" && !path.includes(rest)) {
          invalid.push({ field, message: "is required" });
        } else if (segments.some((segment) => segment === "." || segment === "..")) {
          invalid.push({ field, message: "can't be . or .., which change the path" });
        } else if (segments.slice(0, -1).includes("")) {
          invalid.push({ field, message: "can't start with / or hold //, which change the path" });
        }
        const encoded = segments.map((segment) => encodeURIComponent(segment)).join("/");
        url = url.replace(rest, () => encoded).replace(`{${name}}`, () => encoded);
      } else if (from === "body") {
        body ??= [];
        body.push([field, value]);
      } else if (value === undefined || value === null) {
        continue;
      } else if (from === "query") {
        for (const item of Array.isArray(value) ? value : [value]) query.append(name, String(item));
      } else {
        headers.set(name, String(value));
      }
    }
    if (invalid.length > 0) {
      const error: InvalidInput = {
        title: "Bad Request",
        status: 400,
        code: "invalid_input",
        detail: "the input is not valid",
        errors: invalid,
      };
      return { ok: false, error };
    }
    const init: RequestInit = { method, headers, credentials: client.credentials ?? "include" };
    if (body) {
      headers.set("Content-Type", "application/json");
      init.body = JSON.stringify(Object.fromEntries(body));
    }
    if (options?.signal) init.signal = options.signal;
    const search = query.toString();
    const send = client.fetch ?? fetch;
    const response = await send(client.baseUrl.replace(/\/$/, "") + url + (search && `?${search}`), init);
    if (response.ok) return { ok: true, data: response };
    return { ok: false, error: problem(response.status, await response.text()) };
  } catch (cause) {
    return { ok: false, error: network(cause) };
  }
}

function network(cause: unknown, status = 0): Problem<"network"> {
  const detail = cause instanceof Error ? cause.message : String(cause);
  return { title: "Network Error", status, code: "network", detail };
}

function problem(status: number, text: string): unknown {
  try {
    const body = JSON.parse(text);
    if (body.code === "invalid_input") return { errors: [], ...body };
    if (typeof body.code === "string") return body;
  } catch {
    // Not from the API: a proxy answered, for example.
  }
  return network(`HTTP ${status} without an error of the API`, status);
}
