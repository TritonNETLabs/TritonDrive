import { useEffect, useState } from "react";

/** Route is the hash location split into a page, its arguments and query. */
export interface Route {
  page: string;
  args: string[];
  query: URLSearchParams;
}

export function parseHash(hash: string): Route {
  const h = hash.replace(/^#\/?/, "");
  const [p, q = ""] = h.split("?", 2);
  const parts = p.split("/").filter(Boolean).map(decodeURIComponent);
  return { page: parts[0] ?? "", args: parts.slice(1), query: new URLSearchParams(q) };
}

/** useRoute follows window.location.hash. */
export function useRoute(): Route {
  const [route, setRoute] = useState(() => parseHash(window.location.hash));
  useEffect(() => {
    const onChange = () => setRoute(parseHash(window.location.hash));
    window.addEventListener("hashchange", onChange);
    return () => window.removeEventListener("hashchange", onChange);
  }, []);
  return route;
}

/** go navigates to a page. */
export function go(page: string, ...args: string[]): void {
  window.location.hash = "#/" + [page, ...args.map(encodeURIComponent)].join("/");
}
