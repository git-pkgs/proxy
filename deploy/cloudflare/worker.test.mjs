import assert from "node:assert/strict";
import test from "node:test";
import { nativeRequest } from "./origin.mjs";

test("forward the escaped path, query, credentials and upload body to the configured origin", async () => {
  const upload = new Request("https://packages.example//elsewhere.example/npm/a%2Fb?tag=x%2By", {
    method: "PUT",
    headers: {Authorization: "Bearer fixture", "Content-Type": "application/octet-stream"},
    body: Uint8Array.of(1, 2, 3)
  });
  const request = nativeRequest(upload, "https://native.example");
  assert.equal(request.url, "https://native.example//elsewhere.example/npm/a%2Fb?tag=x%2By");
  assert.equal(request.method, "PUT");
  assert.equal(request.headers.get("Authorization"), "Bearer fixture");
  assert.deepEqual(new Uint8Array(await request.arrayBuffer()), Uint8Array.of(1, 2, 3));
});

test("reject an origin that would recurse or embed credentials", () => {
  const request = new Request("https://packages.example/cargo/config.json");
  for (const origin of ["https://packages.example", "https://user:pass@native.example", "https://native.example/path"]) {
    assert.throws(() => nativeRequest(request, origin));
  }
});
