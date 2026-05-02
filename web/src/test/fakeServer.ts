import { vi } from "vitest";

export interface Call {
  method: string;
  path: string;
  body: unknown;
  headers: Record<string, string>;
}

type Handler = (body: unknown, call: Call) => unknown;

/**
 * fakeServer replaces fetch with a routing table keyed by "METHOD /path"
 * (the path without its query string). A handler returns the JSON reply,
 * or a Response for full control. Unrouted calls fail with a 404.
 */
export function fakeServer(routes: Record<string, Handler | unknown>) {
  const calls: Call[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), "http://localhost");
    const method = (init?.method ?? "GET").toUpperCase();
    const body = typeof init?.body === "string" ? JSON.parse(init.body) : init?.body;
    const call: Call = { method, path: url.pathname + url.search, body, headers: (init?.headers ?? {}) as Record<string, string> };
    calls.push(call);
    const key = `${method} ${decodeURIComponent(url.pathname)}`;
    if (!(key in routes)) {
      return new Response(JSON.stringify({ error: `no route ${key}`, code: "not_found" }), { status: 404 });
    }
    const route = routes[key];
    const out = typeof route === "function" ? (route as Handler)(body, call) : route;
    if (out instanceof Response) return out;
    if (out === undefined) return new Response(null, { status: 204 });
    return new Response(JSON.stringify(out), { status: 200, headers: { "Content-Type": "application/json" } });
  });
  return calls;
}

export function apiError(status: number, error: string, code = "invalid") {
  return new Response(JSON.stringify({ error, code }), { status });
}
