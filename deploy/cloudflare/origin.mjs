export function nativeRequest(request, origin) {
  const incoming = new URL(request.url);
  const target = new URL(origin);
  if (!["https:", "http:"].includes(target.protocol) || target.origin === incoming.origin ||
      target.username || target.password || target.pathname !== "/" || target.search || target.hash) {
    throw new Error("NATIVE_ORIGIN must be a separate HTTP origin");
  }
  target.pathname = incoming.pathname;
  target.search = incoming.search;
  return new Request(target, request);
}

export function forward(request) {
  return fetch(request, {redirect: "manual", cache: "no-store"});
}
