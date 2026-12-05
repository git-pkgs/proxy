# git-pkgs proxy

A caching proxy for package registries. This chart runs it as a Deployment
with a Service, and optionally an Ingress or HTTPRoute, a ServiceMonitor, a
ServiceAccount and a PodDisruptionBudget.

```bash
helm install proxy oci://ghcr.io/git-pkgs/charts/proxy \
  --set config.data.base_url=https://proxy.example.com
```

The defaults give one replica with a 10 GiB volume at `/data`, holding a
SQLite database and the cached artifacts. [`values.yaml`](values.yaml)
describes every value; `values.schema.json` rejects a value the chart doesn't
know, so a misspelled key fails the install instead of being ignored.

## Configuration

`config.data` is the proxy's configuration file, passed through as it is; the
[configuration reference](https://github.com/git-pkgs/proxy/blob/main/docs/configuration.md)
lists the keys. Environment variables override it, and are the place for
secrets:

```yaml
config:
  data:
    base_url: https://proxy.example.com
    database:
      driver: postgres

extraEnv:
  - name: PROXY_DATABASE_URL
    valueFrom:
      secretKeyRef:
        name: proxy-database
        key: url
```

Set `config.existingConfigMap` to use a ConfigMap of your own instead.

The container port follows `config.data.listen`. Set `service.containerPort`
when the listen address comes from an existing ConfigMap or `PROXY_LISTEN`.

## More than one replica

Replicas can't share a SQLite file, so they need:

- `config.data.database.driver: postgres`, with the URL in `PROXY_DATABASE_URL`
- `deploymentStrategy.type: RollingUpdate`
- artifact storage all replicas reach: object storage with
  `persistence.enabled: false`, or a `file://` URL on a `ReadWriteMany` volume

The chart refuses to render more than one replica when the generated
configuration uses SQLite and nothing else can set the database.
`podDisruptionBudget.enabled` adds a budget once there is more than one.

## Cloud credentials

The `ecr` upstream auth type and S3 storage take AWS credentials from the
SDK's default chain. To bind them to the pod, give it a ServiceAccount:

```yaml
serviceAccount:
  create: true
  annotations:
    eks.amazonaws.com/role-arn: arn:aws:iam::123456789012:role/proxy
```

## Exposing the proxy

Use `ingress` or `httpRoute` (Gateway API), not both. Artifacts and hosted
uploads can be large, and most controllers cap the request body and time out
long responses by default; `values.yaml` shows the annotations for
ingress-nginx, and `httpRoute.timeouts` sets the route's.

## Checking an install

```bash
helm test proxy
```

runs a pod that asks the proxy for `/health` through its Service.
