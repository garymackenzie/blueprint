# blueprint-hub Helm chart

Production deployment of the Blueprint hub. For local development use `deploy/compose` instead (`make dev-up`).

## Prerequisites

- Kubernetes 1.29+
- An external **Postgres 16+** database (managed service or operator-run). The hub runs its schema migrations at start-up.
- A Secret holding the connection URL:

```bash
kubectl create secret generic blueprint-db \
  --from-literal=database-url='postgres://user:pass@host:5432/blueprint?sslmode=require'
```

## Install

```bash
helm install hub deploy/helm/hub \
  --set database.existingSecret=blueprint-db \
  --set image.tag=sha-<commit>
```

## Key values

| Value | Default | Notes |
|---|---|---|
| `replicaCount` | `2` | Replicas are stateless; migrations are serialised by an advisory lock |
| `image.tag` | chart `appVersion` | Pin an immutable `sha-<short>` tag in production |
| `database.existingSecret` | `""` | **Recommended.** Secret containing the Postgres URL |
| `database.existingSecretKey` | `database-url` | Key in that Secret |
| `database.url` | `""` | Fallback: chart creates a Secret (avoid real credentials in values files) |
| `log.level` / `log.format` | `info` / `json` | |
| `nats.url` | `""` | NATS with JetStream; required for more than one replica |
| `nats.auth.existingSecret` + `credsKey` or `nkeyKey` | `""` | Secret with the hub's NATS creds file or nkey seed |
| `nats.tls.existingSecret` / `caKey` | `""` / `ca.crt` | Secret with the CA of the NATS server's certificate (a cert-manager Secret works) |
| `nats.tls.clientCert` | `false` | Also present `tls.crt`/`tls.key` from that Secret (mutual TLS) |
| `podDisruptionBudget.enabled` | `true` | Only rendered when `replicaCount > 1` |

The hardened defaults are: non-root user 65532, read-only root filesystem, all capabilities dropped, `RuntimeDefault` seccomp, and no service-account token mounted.

For more than one replica, set `nats.url` to a NATS server with JetStream (ADR-0004), and sign the hub in with `nats.auth` or a client certificate (`nats.tls`), limited to the permissions in [`deploy/nats/hub-permissions.conf`](../../nats/hub-permissions.conf): see [Securing NATS](../../../docs/guides/nats.md). The hub serves the web UI on the same port as the API: see the [web UI guide](../../../docs/guides/web-ui.md).

## First admin token

Nobody can sign in until an admin token exists. Create it in the running hub, where the database URL is already set ([access guide](../../../docs/guides/access.md)):

```bash
kubectl exec deploy/hub-blueprint-hub -- /usr/local/bin/app admin-token create --name you
```

## Agent CA (machine registration)

Registration is off until you give the hub an intermediate CA (ADR-0008):

```bash
# managed: an intermediate from `bp ca init`; external: one signed by your enterprise CA
kubectl create secret generic bp-hub-ca --from-file=ca.crt=intermediate.pem --from-file=ca.key=intermediate-key.pem
helm upgrade --install hub deploy/helm/hub --set ca.mode=managed --set ca.existingSecret=bp-hub-ca ...
```

`ca.crt` is a PEM bundle: the intermediate first, then any CAs above it, ending with the root. Include the root: agents pin it, so you can replace the intermediate later without re-registering every agent (the hub warns at start-up if it is missing). Lab mode, where the hub generates its own CA, is for Docker Compose only (`make dev-up`).

## Hub certificate (TLS)

By default the hub serves plain HTTP and expects TLS to be terminated in front of it. To have the hub serve HTTPS itself:

```bash
# a certificate from cert-manager (or any kubernetes.io/tls Secret); rotations are picked up without a restart
helm upgrade ... --set tls.mode=provided --set tls.existingSecret=bp-hub-tls
# or a certificate the hub issues itself from the agent CA (agents already trust it)
helm upgrade ... --set tls.mode=blueprint --set 'tls.hostnames={hub.example.com}'
```

Outside Kubernetes, a single hub can also use `--tls-mode letsencrypt --tls-hostnames hub.example.com`, which needs the hub to be reachable on port 443 at that name.

## Ingress

`ingress.enabled=true` with `ingress.host` (and `ingress.tlsSecret`, `ingress.className`) puts the hub's HTTP API, UI and machine registration behind an Ingress that terminates TLS, the usual setup with `tls.mode=off`. Agent tunnels never go through it.

## Registration through site relays

Node agents at a site where only the relay reaches the hub register and renew through the relay (ADR-0022), still encrypted end to end. With `tls.mode` on, the hub serves those requests itself. With TLS terminated in front (`tls.mode=off`), the hub forwards them to the front end: `relay.registrationUpstream` (`host:port`), which defaults to `<ingress.host>:443` when the ingress is enabled. The hub must be able to reach that address; override it, for example with the ingress controller's Service, if the public name doesn't resolve inside the cluster.

## Agent tunnels

With a CA mode set, the hub also listens for agent tunnels on port 8443 (ADR-0009), exposed by the `<release>-tunnel` Service (type `LoadBalancer` by default). Agents authenticate with mutual TLS, so this must be **TCP pass-through**: point agents straight at the load balancer, not at an HTTP ingress.
