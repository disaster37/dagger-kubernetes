# ADR-076: Remote-CI telemetry provisioning

> **Revision (2026-12-28, ADR-080 / SEC-001, plan §4.5):** **automatic token
> distribution is removed.** Provisioning no longer mints a credential of any
> kind and never calls the GitHub Actions secrets API: it writes only the two
> non-secret variables `DAGGER_KUBERNETES_URL` and `DAGGER_KUBERNETES_ORG`
> (OTLP export settings are generated in the workflow snippet). A telemetry
> service account (`dct_`, scope `telemetry`, bound to an explicit repository
> allowlist) is created by an administrator, and its token is placed **manually**
> in the repository's Actions secret `DAGGER_TELEMETRY_TOKEN`. Repositories
> provisioned before this change hold the legacy `DAGGER_KUBERNETES_TOKEN`
> secret; run `Deprovision` (or delete it at the forge) after revoking the old
> `dag_` token.


## Status
Accepted

## Context
Issue #91 use case 3: nothing executes in dagger-kubernetes; the Dagger CLI
runs on a GitHub Actions runner and traces/logs/metrics must flow to
dagger-kubernetes out of the box. The supervisor auto-provisions the GitHub
repo env vars + secrets needed for this.

## Decision
- `TelemetryProvisioningService` provisions on the GitHub repo:
  - Secret `DAGGER_KUBERNETES_TOKEN` (org-scoped token from
    `OrgService.EnsureToken`), encrypted with the repo's Actions public key
    using libsodium `crypto_box_seal` (ephemeral keypair + blake2b-512-derived
    nonce, `golang.org/x/crypto/nacl/box`).
  - Variables `DAGGER_KUBERNETES_URL` (supervisor public URL) and
    `DAGGER_KUBERNETES_ORG` (org slug).
- New `domain.GitHubActionsAPI` interface (implemented by `repository.GitHubClient`)
  exposes: `GetActionsPublicKey`, `PutActionsSecret`, `CreateActionsVariable`,
  `UpdateActionsVariable`, `DeleteActionsSecret`, `DeleteActionsVariable`,
  `GetCollaboratorPermission`, `GetRepoContents`, `ListRepoTree`.
- Provisioning status persisted on `RepoSetting.TelemetryProvisioning`
  (additive, rides kind 51). Re-running `Provision` is idempotent
  (PUT/PATCH semantics); partial failure records which steps succeeded.
- Kill switch: `forge.github.telemetry_provisioning_enabled` (default false).
- REST endpoints (org admin for provision/deprovision, org member for
  status/snippet):
  - `POST/DELETE /api/v1/orgs/:org/github/repos/:owner/:repo/telemetry/provision`
  - `GET /api/v1/orgs/:org/github/repos/:owner/:repo/telemetry/status`
  - `GET /api/v1/orgs/:org/github/repos/:owner/:repo/telemetry/workflow`
    (generated `.github/workflows/dagger-telemetry.yaml` snippet)
- Trace origin classification (D9): `TraceMeta.Origin` = `"remote-ci"` when
  `dagger.io/ci.vendor` is present AND `(orgID, ci_repo)` matches a
  telemetry-mode repo; `"dagger-kubernetes"` when correlated to a
  `CheckRunRecord`/`WorkflowRun`; else `"user"`. `TraceMeta.RunKind` =
  `"checks"`/`"workflow"`/`""`. Both ride `kindUpsertTraceIngest` (kind 12).
- Token scopes required on the forge token: `repo` (classic) or fine-grained
  `Administration: write` for the Actions secrets/variables API.

## Consequences
Org-token rotation requires re-provisioning (the old secret is overwritten on
re-run). The plaintext token exists only transiently in `Provision` memory;
sealed ciphertexts are never logged (CWE-532).
