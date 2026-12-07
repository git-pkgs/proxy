Run Wrangler from this directory. Set `NATIVE_ORIGIN` to the origin of the native proxy, including the scheme. Use a hostname that reaches native directly. Set the native proxy's `base_url` to the public address clients use so package downloads return through the Worker.

For a local proxy listening on port 8080, run:

```sh
wrangler dev --local --var NATIVE_ORIGIN:http://127.0.0.1:8080
```

The Worker forwards package requests, uploads and redirects. New registries are available at the Worker URL as soon as the native proxy serves them.
