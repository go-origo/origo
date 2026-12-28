export interface ClientOptions {
  /** Where the API is, such as "http://localhost:8080". */
  baseUrl: string;
  /** "include" by default: a session cookie also goes to an API on another origin. */
  credentials?: RequestCredentials;
  /** Sent with every request. A Headers object may change between calls. */
  headers?: HeadersInit;
  /** Replaces the global fetch. */
  fetch?: (url: string, init: RequestInit) => Promise<Response>;
}

export interface CallOptions {
  signal?: AbortSignal;
}

/** What a call returns. It never throws: a request without an answer is the error "network". */
export type Result<T, E> = { ok: true; data: T } | { ok: false; error: E };

export interface Problem<Code extends string> {
  title: string;
  /** The HTTP status, or 0 without an answer. */
  status: number;
  code: Code;
  detail: string;
}

export interface InvalidInput extends Problem<"invalid_input"> {
  errors: { field: string; message: string }[];
}
