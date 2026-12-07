import {forward, nativeRequest} from "./origin.mjs";

const conditions = ["authorization", "proxy-authorization", "cookie", "range",
  "if-match", "if-none-match", "if-modified-since", "if-unmodified-since", "if-range"];

export async function serve(request, origin, documents) {
  const native = nativeRequest(request, origin);
  const url = new URL(request.url);
  const doc = Object.hasOwn(documents, url.pathname) && documents[url.pathname];
  if (!doc || request.method !== "GET" || url.search || conditions.some(h => request.headers.has(h))) {
    return forward(native);
  }

  const headers = new Headers(native.headers);
  headers.set("If-None-Match", doc.etag);
  const response = await forward(new Request(native, {headers}));
  if (response.status !== 304) return response;
  if (response.headers.get("ETag") !== doc.etag || response.headers.has("Content-Encoding")) {
    return forward(native);
  }

  const confirmed = new Headers(response.headers);
  for (const [name, values] of Object.entries(doc.headers)) {
    if (!confirmed.has(name)) {
      for (const value of values) confirmed.append(name, value);
    }
  }
  confirmed.delete("Content-Length");
  const body = doc.body ? Uint8Array.from(atob(doc.body), char => char.charCodeAt(0)) : null;
  return new Response(body, {headers: confirmed});
}
