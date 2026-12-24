# Cloud Build pull-request validation

## Diagnosis for PR #14

Read-only inspection of the configured GCP project found no global Cloud Build run for commit `e17b58a4b2fc290ca232ad2c24fdee9d80ed81af`. Its matching production trigger accepts only pushes to `^emoney$` and uses `cloudbuild/production-cloudbuild.yaml`. The recorded metrics-sidecar builds were for `emoney`, not PR #14. No matching trigger was found in `asia-northeast1` in that project. This does not rule out a trigger in another project or region.

The production trigger does not reference `cloudbuild/cloudbuild.yaml`, so updating that repository file cannot make this production trigger validate a PR against `develop`. Keep the production release trigger separate from PR validation.

## Repository configuration prepared

`cloudbuild/pull-request.yaml` performs validation without publishing or deploying:

1. Build the Dockerfile under a local image tag derived from `$BUILD_ID`. The Dockerfile runs `go test -race ./...` and `go vet ./...` before compiling.
2. Run pinned `govulncheck` using Go 1.27.5.

There are no registry push steps, release branch tags, deployment steps, custom substitutions, or secrets in this configuration. It uses Cloud Logging, so a user-managed build service account must be allowed to write logs.

## GCP setup and approval boundary

The dedicated `metrics-sidecar-pr-validation` trigger and `metrics-sidecar-pr-ci` service account were provisioned in the owner-approved project after explicit approval. The account has only the project-level `roles/logging.logWriter` grant. All eight pre-existing global triggers were compared before and after provisioning and remained unchanged.

The owner also approved one validation build. `gcloud builds triggers run` cannot start a GitHub pull-request trigger, so validation starts through the normal PR event. The repository member's setup-documentation update generates that event without changing application code. Additional IAM roles, changes to existing production triggers, and extra manual validation runs are outside that approval.

Creating equivalent resources in another project, broadening permissions, or changing existing infrastructure requires explicit approval. The configuration is:

| Setting | Proposed value |
| --- | --- |
| Project | Owner-approved CI project |
| Region | `global` for the existing first-generation GitHub integration |
| Service account | `metrics-sidecar-pr-ci@<approved-project>.iam.gserviceaccount.com` |
| Project role | `roles/logging.logWriter` only |
| Source access | No storage role granted; if checkout requires a Cloud Storage source archive, request separate approval for bucket-scoped `roles/storage.objectViewer` on the necessary source bucket; do not grant project-wide storage access |
| Trigger name | `metrics-sidecar-pr-validation` |
| Repository | `retail-ai-inc/metrics-sidecar` |
| Event/filter | Pull requests targeting `^develop$` |
| Build config | `cloudbuild/pull-request.yaml` |
| External contributions | `COMMENTS_ENABLED_FOR_EXTERNAL_CONTRIBUTORS_ONLY` |
| Check reporting | `--include-logs-with-status` |
| Existing release trigger | No changes |

The equivalent creation command is shown for reference. Do not rerun it against a different project or change existing infrastructure without approval:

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

Validate the trigger against the updated PR commit and confirm both build steps finish successfully and a Cloud Build check is attached to the same commit on GitHub. A local Docker build does not establish that a remote Cloud Build run occurred. Read the actual Cloud Build result before declaring remote validation successful.
