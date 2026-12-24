# Cloud Build pull-request validation

## Diagnosis for PR #14

Read-only inspection of the configured GCP project found no global Cloud Build run for commit `e17b58a4b2fc290ca232ad2c24fdee9d80ed81af`. Its matching production trigger accepts only pushes to `^emoney$` and uses `cloudbuild/production-cloudbuild.yaml`. The recorded metrics-sidecar builds were for `emoney`, not PR #14. No matching trigger was found in `asia-northeast1` in that project. This does not rule out a trigger in another project or region.

The production trigger does not reference `cloudbuild/cloudbuild.yaml`, so updating that repository file cannot make this production trigger validate a PR against `develop`. Keep the production release trigger separate from PR validation.

## Repository configuration prepared

`cloudbuild/pull-request.yaml` performs validation without publishing or deploying:

1. Build the Dockerfile under a local image tag derived from `$BUILD_ID`. The Dockerfile runs `go test -race ./...` and `go vet ./...` before compiling.
2. Run pinned `govulncheck` using Go 1.27.5.

There are no registry push steps, release branch tags, deployment steps, custom substitutions, or secrets in this configuration. It uses Cloud Logging, so a user-managed build service account must be allowed to write logs.

## Proposed GCP setup — approval required

No GCP resources or IAM bindings have been changed. Before applying the following setup, obtain explicit approval for the target project, service account, permissions, trigger, and validation build. The currently inspected project hosts production builds; select an owner-approved CI/development project if available.

The proposed changes are:

| Setting | Proposed value |
| --- | --- |
| Project | Owner-approved CI project |
| Region | `global` for the existing first-generation GitHub integration |
| Service account | `metrics-sidecar-pr-ci@<approved-project>.iam.gserviceaccount.com` |
| Project role | `roles/logging.logWriter` only |
| Source access | If checkout requires a Cloud Storage source archive, request separate approval for bucket-scoped `roles/storage.objectViewer` on the necessary source bucket; do not grant project-wide storage access |
| Trigger name | `metrics-sidecar-pr-validation` |
| Repository | `retail-ai-inc/metrics-sidecar` |
| Event/filter | Pull requests targeting `^develop$` |
| Build config | `cloudbuild/pull-request.yaml` |
| External contributions | `COMMENTS_ENABLED_FOR_EXTERNAL_CONTRIBUTORS_ONLY` |
| Check reporting | `--include-logs-with-status` |
| Existing release trigger | No changes |

After the account/permissions are provisioned with approval, create the trigger using the approved project. This command is documentation, not an action already taken:

```sh
gcloud builds triggers create github \
  --project=APPROVED_PROJECT \
  --region=global \
  --name=metrics-sidecar-pr-validation \
  --repo-owner=retail-ai-inc \
  --repo-name=metrics-sidecar \
  --pull-request-pattern='^develop$' \
  --comment-control=COMMENTS_ENABLED_FOR_EXTERNAL_CONTRIBUTORS_ONLY \
  --build-config=cloudbuild/pull-request.yaml \
  --service-account=projects/APPROVED_PROJECT/serviceAccounts/metrics-sidecar-pr-ci@APPROVED_PROJECT.iam.gserviceaccount.com \
  --include-logs-with-status
```

The provisioning/running identity needs the relevant Cloud Build permissions and `iam.serviceAccounts.actAs` on this account. Do not grant deployment, registry-write, Secret Manager, or production build-account access to the PR service account. If an existing GitHub connection is unavailable in the approved project, its setup also requires approval.

After approval, validate the trigger against the updated PR commit and confirm both build steps finish successfully and a Cloud Build check is attached to the same commit on GitHub. A local Docker build does not establish that a remote Cloud Build run occurred.
