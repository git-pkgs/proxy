import assert from "node:assert/strict";
import test from "node:test";
import worker from "./worker.mjs";

test("the bundled Cargo document uses the public base URL from the Go build", async t => {
  const base = process.env.PUBLIC_BASE_URL;
  t.mock.method(globalThis, "fetch", r => {
    assert.equal(r.url, "https://native.example/cargo/config.json");
    const etag = r.headers.get("If-None-Match");
    if (!base) {
      assert.equal(etag, null);
      return new Response("native");
    }
    assert.ok(etag);
    return new Response(null, {status: 304, headers: {ETag: etag}});
  });
  const response = await worker.fetch(new Request("https://packages.example/cargo/config.json"),
    {NATIVE_ORIGIN: "https://native.example"});
  if (base) {
    assert.equal((await response.json()).dl, base.replace(/\/+$/, "") + "/cargo/crates/{crate}/{version}/download");
  } else {
    assert.equal(await response.text(), "native");
  }
});
