# ADR-083: Shared S3 credentials through MinIO existingSecret

**Status:** Accepted

**Date:** 2026-12-30

## Context

The bundled MinIO subchart already supports `minio.existingSecret`. Its
contract requires a Secret with `rootUser` and `rootPassword` keys and ignores
`minio.rootUser/rootPassword` in that mode.

The parent chart did not honor the same source for its S3 clients. It always
rendered `engine-s3-auth` from `minio.rootUser/rootPassword`, with `minioadmin`
fallbacks, and injected that Secret into the supervisor and Zot image-cache
mirrors. Setting `existingSecret` alone could therefore give MinIO and its
clients different credentials, or silently give clients the public defaults.
Removing the explicit root values was not a valid fix: they remain a supported
mode for existing installations.

## Decision

Support both credential modes, with `minio.existingSecret` taking precedence
whenever it is non-empty and `minio.enabled=true`:

| Mode | MinIO pod | Supervisor and Zot mirrors | Parent Secret |
|---|---|---|---|
| Explicit root values (default) | Subchart Secret, keys `rootUser`/`rootPassword` | `engine-s3-auth`, keys `accessKey`/`secretKey` | Rendered from `minio.rootUser/rootPassword` |
| Existing Secret | `minio.existingSecret`, keys `rootUser`/`rootPassword` | The same Secret and keys, referenced directly | `engine-s3-auth` is not rendered |

The existing Secret contains the credentials in both modes' native key names;
no lookup or copy is performed. Supervisor env vars retain their existing names
(`DAGGER_KUBERNETES_CACHE_S3_ACCESS_KEY`/`..._SECRET_KEY`), and Zot retains
`AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`; only their `secretKeyRef` name and
key change.

References to `minio.existingSecret` are required (`optional: false`), so a
missing Secret or key cannot silently fall back to another credential chain.
Chart-managed `engine-s3-auth` references remain optional for compatibility
with the external-S3/AWS-env behavior.

When `minio.enabled=false`, setting `minio.existingSecret` fails the render
instead of being silently ignored; external-S3 deployments must unset it and
use the existing `engine-s3-auth`/AWS-env credential path.

### Checksum and rotation

`checksum/secret` includes `engine-s3-auth` only when the parent renders it.
External Secret data is not read with `lookup` and is not hashed. Changing the
Secret name or key references changes the pod template and rolls consumers;
rotating data inside an unchanged external Secret requires an explicit rollout
of MinIO, the supervisor and the Zot mirrors. Zot also carries
`checksum/s3-credentials`: explicit root-value rotation changes that digest and
rolls the mirrors, while existing-secret mode hashes only the name/key refs.

## Alternatives considered

- **Copy the existing Secret into `engine-s3-auth` with `lookup`:** rejected.
  Lookups are unavailable during offline rendering, duplicate credential
  ownership, and can leave a stale copy after rotation.
- **Remove `minio.rootUser/rootPassword`:** rejected. It breaks the explicit
  mode and makes clients fall back to public defaults instead of failing or
  using the selected Secret.
- **Add an unrelated parent-only secret reference:** rejected for bundled
  MinIO. Two independently configured credential sources could drift; one
  `minio.existingSecret` must identify the source for both server and clients.

## Consequences

- Existing installations that leave `minio.existingSecret` empty keep their
  current resources, env refs and checksum behavior.
- Switching to `existingSecret` removes the chart-managed `engine-s3-auth` and
  subchart-managed `<release>-minio` Secrets from the release. Create the
  external Secret with the current credentials before upgrading, then roll out
  all consumers.
- Switching back to explicit values recreates `engine-s3-auth`; set strong
  `minio.rootUser/rootPassword` values before that upgrade.
- Rendering tests cover both modes, precedence over explicit values, the MinIO,
  supervisor and Zot refs, required external refs, absence of public defaults,
  disabled-MinIO validation, mode-switch rollouts, and checksum behavior in
  `tests/helm/s3_credentials_test.go`.
