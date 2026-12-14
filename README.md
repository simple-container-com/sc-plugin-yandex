# sc-plugin-yandex

[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)

Yandex Cloud driver plugin for [Simple Container](https://github.com/simple-container-com/api). Extracted from the SC monolith's `pkg/clouds/{yandex,pulumi/yandex}` subtrees as the **second out-of-tree sc-plugin** per the [`sc-plugin-architecture`](https://github.com/simple-container-com/forge/tree/main/docs/design/2026-10-24/sc-plugin-architecture) design.

A plugin binary lets SC drive Yandex Cloud resources without SC core having to vendor the (~110 MB) `pulumi-yandex` SDK. The plugin talks to SC core's running Pulumi engine over the SC plugin bus, registers resources against the SAME monitor, and shows up in state exactly as the in-tree driver did.

## What this plugin does

**V2 — full in-tree surface**:
- **DNS registrar** (`type: yc-dns`): zone lookup (or creation with `provision: true`), bulk + per-record DNS, override-host rule (API Gateway), domain-for-endpoint shortcut.
- **Provider** (`pulumi:providers:yandex`): the explicit `type: yandex` provider resource consumed by every other YC resource.
- **Object Storage bucket** (`type: yc-bucket`): bucket + IAM role binding scoped to that bucket (`StorageBucketIamBinding`). `scope: folder` falls back to a folder-level `ResourcemanagerFolderIamMember` (additive — never `...FolderIamPolicy`). The bucket-scoped binding needs the provisioning identity to hold `storage.admin` (setting a bucket's access bindings is refused with `Unable to Attach Resource Policies` for `storage.editor` alone); `scope: folder` only needs `resource-manager.admin`.
- **Serverless Container** (`type: yc-serverless-container`): single-image template with revision deploy.
- **State storage** (`type: yc-object-storage`): Pulumi DIY backend over YC Object Storage via SigV4. `provision: true` creates the bucket for you (see below).

### State storage bucket

```yaml
provisioner:
  type: pulumi
  config:
    state-storage:
      type: yc-object-storage
      config:
        credentials: "${auth:yc}"       # static accessKey/secretAccessKey are required
        bucketName: myproject-sc-state
        provision: true                 # create the bucket if it does not exist
    secrets-provider:
      type: passphrase
      config:
        passPhrase: "${secret:state-passphrase}"
```

With `provision: true` the plugin's `InitStateStore` RPC (pre-engine, before Pulumi
opens the backend) checks the bucket and creates it if absent, with **versioning
enabled** so a clobbered state file is recoverable. The bucket is deliberately NOT a
Pulumi resource: it cannot live in the state it exists to hold. It is created over
the S3 API with the static key pair, so the service account needs **`storage.editor`**
(or `storage.admin`) on the folder — granted out of band by whoever owns the folder.
IAM grants take tens of seconds to propagate, so a refused first attempt is retried
before failing.

- **Idempotent**: an existing bucket is reused untouched. Nothing is re-created or
  re-configured on later runs, and versioning is not reconciled (turning it off is an
  operator decision, not a deploy side effect).
- **HTTP 403 is never treated as "absent"** — bucket names are global, and a 403 means
  the name is taken by another account or the credentials lack the role.
- `provision: false` (the default) keeps the old behaviour: the bucket must already
  exist, created by hand or by a `yc-bucket` resource in another stack.
- The static access key pair is required in both modes; the service-account key alone
  cannot sign Object Storage requests.

Compute processors wire bucket env vars into downstream serverless-container runtime via the standard SC compute-processor path.

## Install

### Download a release binary

Pre-built binaries for each platform are attached to each GitHub Release:

| GOOS   | GOARCH | Binary filename                      |
|--------|--------|--------------------------------------|
| linux  | amd64  | `sc-plugin-yandex-linux-amd64`       |
| linux  | arm64  | `sc-plugin-yandex-linux-arm64`       |
| darwin | arm64  | `sc-plugin-yandex-darwin-arm64`      |

darwin/amd64 (Intel Macs) and Windows are intentionally unsupported.

### Let SC fetch it for you

SC core v2026.10+ resolves plugins directly from a GitHub Release — specify a `source:` block in `plugins:` instead of hand-placing a binary. SC caches the binary under `~/.sc/plugins/<repo>/<version>/` and sha256-verifies on every spawn.

## Configure in `server.yaml`

```yaml
schemaVersion: 1.0

provisioner:
  type: pulumi
  config:
    organization: your-org
    state-storage: { type: s3-bucket, config: {...} }
    secrets-provider: { type: awskms, config: {...} }

plugins:
  yandex:
    source:
      type: github-release
      repository: simple-container-com/sc-plugin-yandex
      version: v2026.10.25-<short-sha>   # pin a specific release

resources:
  registrar:
    type: yc-dns
    config:
      credentials: ${secret:YC_SA_KEY}       # service-account JSON key
      folderId:    ${env:YC_FOLDER_ID}
      zoneName:    your-zone.example.com
      certificateId: ${env:YC_CERT_ID}       # optional — for ProvisionDomainForEndpoint

  resources:
    staging:
      resources: {}
```

The service-account key is a Yandex Cloud SA JSON key (not an OAuth token). The SA needs:
- `dns.editor` on the folder owning the DNS zone (for record / zone operations).
- `serverless.apigateways.editor` on the folder (for ProvisionDomainForEndpoint).
- `cert-manager.certificates.downloader` if `certificateId` is set.

### Creating the DNS zone (`provision: true`)

By default the registrar only looks the zone up: it must already exist in `folderId`.
When a domain's nameservers were pointed at `ns1.yandexcloud.net` / `ns2.yandexcloud.net`
before any zone existed, set `provision: true` and the registrar creates it:

```yaml
resources:
  registrar:
    type: yc-dns
    config:
      credentials: "${auth:yc}"   # must carry serviceAccountKey and folderId
      zoneName: your-zone.example.com
      provision: true
```

- **Idempotent**: a public zone with the effective resource name (`zoneResourceName`,
  default `zoneName` with dots replaced by hyphens) that serves `zoneName` is reused
  untouched. Nothing is updated on later runs.
- **Never a second zone for one domain**: if the folder already has a public zone serving
  `zoneName` under another resource name, the run fails and names it — set
  `zoneResourceName` (or `zoneId`) to it and drop `provision`. A private zone with the same
  domain does not count; it is not authoritative on the internet.
- The zone is created with **deletion protection** and is NOT a Pulumi resource, so
  removing the registrar or destroying the stack never deletes it.
- It runs on preview too, because the preview has to resolve the zone id every
  recordset is planned against.
- Needs `dns.editor` on the folder and a service-account key (`serviceAccountKey`);
  `zoneId` cannot be combined with `provision`. A refused first attempt (IAM still
  propagating) is retried for about 30 seconds before failing.

**Yandex Cloud caveats worth re-reading before deploying anything** — SC's `forge/CLAUDE.md` has a dedicated section titled "Yandex Cloud: a green deploy is not a running container". The headline rules:
- A **failed revision deploy is only a WARNING** — assert the revision exists after any serverless-container deploy with `yc serverless container revision list`.
- `PORT` is reserved — a revision that sets it is refused.
- The Lambda base image is rejected — use `public.ecr.aws/amazonlinux/amazonlinux:2023`.
- **Nothing streams over HTTP** — streaming rides an API Gateway WebSocket.
- Older SC versions LEAKED the SA private key in deploy logs — rotate if you ever shipped from a workflow pinned below SC `v2026.9.16`.

## Repository layout

```
sc-plugin-yandex/
  api/                              # Go module — config structs for SC core
    auth.go, bucket.go, container.go, registrar.go, yandex.go  # lifted configs
    init.go                         # api.RegisterProviderConfig + ProvisionerFieldConfig
    go.mod                          # imports: SC's pkg/api only. NO pulumi-yandex.
  plugin/                           # Go module — the plugin binary
    cmd/sc-plugin-yandex/
      main.go                       # SCCloudPluginServer implementation (v1: registrar)
    internal/
      registrar.go                  # lifted driver code — the Pulumi DNS registrar
      bucket.go, serverless_container.go, provider.go, compute_proc.go, docker.go, credentials.go
                                    # lifted but NOT YET wired through the plugin bus (v2+)
    go.mod                          # imports: pulumi-yandex SDK + SC plugin runtime
  LICENSE                           # MIT
  CODEOWNERS
  README.md                         # this file
  .github/workflows/release.yml     # auto-release on push to main (CalVer)
```

**Two Go modules.** SC core imports `/api` at build time to register the yandex / yc-* types in its config-tier map and generate schemas; the `/plugin` module and its heavy `pulumi-yandex` SDK dependency never cross that boundary. Same pattern as `sc-plugin-cloudflare`, same decision point in the design doc.

## Compatibility

| sc-plugin-yandex | SC core (`simple-container-com/api`) | Pulumi SDK | pulumi-yandex |
|---|---|---|---|
| v0.0.x (initial) | main after sc-plugin/surface-complete lands | sdk/v3 v3.245.0 | v1.1.0 |

The plugin binary vendors its own `pulumi-yandex` SDK; SC core's version doesn't matter after this plugin is pinned. SC core's `pulumi/sdk/v3` version MUST match the plugin's — a mismatch breaks the shared monitor gRPC protocol.

## License

[MIT](./LICENSE).
