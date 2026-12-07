Run Wrangler from this directory. Set `NATIVE_ORIGIN` to the origin of the native proxy, including the scheme. Use a hostname that reaches native directly. Set the native proxy's `base_url` to the public address clients use so package downloads return through the Worker.

For a local proxy listening on port 8080, run:

```sh
wrangler dev --local --var NATIVE_ORIGIN:http://127.0.0.1:8080
```

The Worker forwards package requests, uploads and redirects. New registries are available at the Worker URL as soon as the native proxy serves them.

To include fixed registry responses in the bundle, set `PUBLIC_BASE_URL` in the build environment to the native proxy's `base_url`. Wrangler runs the Go generator during the build. With the variable unset, all requests go through native.

For a fixed document such as Cargo's `config.json`, the Worker sends its ETag with the original GET. Native checks the route and its current configuration. A matching 304 lets the Worker return its bundled bytes. A changed document, a disabled ecosystem or an access refusal goes straight back to the client. Each request still makes a round trip to native. Cooldown filtering, artifact downloads and requests with client credentials run on native.
