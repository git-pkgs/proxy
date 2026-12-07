import assert from "node:assert/strict";
import test from "node:test";
import {serve} from "./serve.mjs";

const root = "https://native.example";
const request = (path, init) => new Request("https://packages.example" + path, init);
const doc = {body: "AH//", headers: {"Content-Type": ["application/octet-stream"]}, etag: '"static-fixture"'};
const documents = {"/example/index": doc};

test("native can enable a registry while the Worker is running an older bundle", async t => {
  let enabled = false;
  const native = t.mock.method(globalThis, "fetch", r => {
    assert.equal(r.headers.get("If-None-Match"), null);
    return new Response(enabled ? "new registry" : "disabled", {status: enabled ? 200 : 404});
  });
  assert.equal((await serve(request("/example/index"), root, {})).status, 404);
  enabled = true;
  assert.equal(await (await serve(request("/example/index"), root, {})).text(), "new registry");
  assert.equal(native.mock.callCount(), 2);
});

test("serve the built bytes only after native confirms the representation", async t => {
  let answer = new Response(null, {status: 304, headers: {ETag: doc.etag, "Content-Security-Policy": "sandbox"}});
  t.mock.method(globalThis, "fetch", r => {
    assert.equal(r.headers.get("If-None-Match"), doc.etag);
    return answer;
  });
  const get = () => serve(request("/example/index"), root, documents);
  const confirmed = await get();
  assert.equal(confirmed.status, 200);
  assert.equal(confirmed.headers.get("Content-Security-Policy"), "sandbox");
  assert.equal(confirmed.headers.get("Content-Type"), "application/octet-stream");
  assert.deepEqual(new Uint8Array(await confirmed.arrayBuffer()), Uint8Array.of(0, 127, 255));
  for (const [status, text] of [[200, "changed"], [403, "private"], [404, "disabled"], [503, "unavailable"]]) {
    answer = new Response(text, {status});
    const response = await get();
    assert.equal(response.status, status);
    assert.equal(await response.text(), text);
  }
});

test("retry an unconfirmed 304 without a Worker validator", async t => {
  const native = t.mock.method(globalThis, "fetch", r => r.headers.has("If-None-Match")
    ? new Response(null, {status: 304}) : new Response("native body"));
  const response = await serve(request("/example/index"), root, documents);
  assert.equal(await response.text(), "native body");
  assert.equal(native.mock.callCount(), 2);
});

test("forward downloads and client conditions once", async t => {
  const native = t.mock.method(globalThis, "fetch", r => r.headers.has("If-None-Match")
    ? new Response(null, {status: 304}) : new Response("native"));
  for (const [path, headers] of [
    ["/example/archive.tar", {}], ["/example/index", {Authorization: "Bearer fixture"}],
    ["/example/index", {"If-None-Match": '"client"'}], ["/example/index", {Range: "bytes=0-4"}],
    ["/example/index?mirror=private", {}]
  ]) {
    await serve(request(path, {headers}), root, documents);
    const forwarded = native.mock.calls.at(-1).arguments[0];
    assert.equal(forwarded.headers.get("If-None-Match"), headers["If-None-Match"] ?? null);
  }
  assert.equal(native.mock.callCount(), 5);
});
