# Deploying scorecard

Scorecard runs as one Datum Compute `Workload` in `us-central-1`, exposed at
`https://scorecard.datum.net`. SQLite lives on the instance's ephemeral disk;
Litestream streams it to a GCS bucket and restores it on boot.

## Build and push

The `Publish` workflow builds and pushes `ghcr.io/datum-cloud/scorecard` on
every push to `main` (tag `main`, plus `sha-…`) and on `v*` tags (semver).

To build locally:

```sh
make image TAG=<tag>
docker login ghcr.io -u <github-user>   # token with write:packages
docker push ghcr.io/datum-cloud/scorecard:<tag>
```

## Secrets

Both Secrets live in the `datum-cloud` project. Values are placeholders; never
commit real ones.

`scorecard-env` holds environment variables loaded through `envFrom`:

```sh
datumctl apply --project datum-cloud -f - <<'EOF'
apiVersion: v1
kind: Secret
metadata:
  name: scorecard-env
stringData:
  SCORECARD_MCP_API_KEY: <mcp-api-key>
  SCORECARD_SESSION_KEY: <session-key>
  OIDC_ISSUER: <oidc-issuer-url>
  OIDC_CLIENT_ID: <oidc-client-id>
  OIDC_CLIENT_SECRET: <oidc-client-secret>
  LITESTREAM_GCS_BUCKET: <gcs-bucket-name>
  <BILLING_VAR>: <billing-value>
EOF
```

`scorecard-gcs` holds the service-account key Litestream uses, mounted at
`/var/run/secrets/gcs/key.json`:

```sh
datumctl apply --project datum-cloud -f - <<'EOF'
apiVersion: v1
kind: Secret
metadata:
  name: scorecard-gcs
stringData:
  key.json: |
    <service-account-key-json>
EOF
```

The service account needs `roles/storage.objectAdmin` on the bucket.

## Deploy

1. Set the image tag in `deploy/workload.yaml` (replace `<tag>`).
2. Deploy the workload:

   ```sh
   datumctl compute deploy -f deploy/workload.yaml --project datum-cloud
   ```

3. Apply the NetworkService and HTTPProxy:

   ```sh
   datumctl apply -f deploy/networkservice.yaml --project datum-cloud
   datumctl apply -f deploy/httpproxy.yaml --project datum-cloud
   ```

4. Create the DNS record (see below), then confirm the HTTPProxy reports
   `Programmed` and `CertificatesReady`:

   ```sh
   datumctl get httpproxy scorecard -o yaml --project datum-cloud
   ```

Watch the rollout with `datumctl compute rollout scorecard --project datum-cloud`
and logs with `datumctl compute logs scorecard --project datum-cloud`.

## DNS

`agents.datum.net` is a `CNAME` in the `datum.net` zone (DNSZone
`datum-net-xq088a`), pointing at the HTTPProxy's canonical hostname
(`status.canonicalHostname`, a `*.datumproxy.net` name), with purpose `Routing`
and managed by the user. Mirror it for `scorecard.datum.net`:

- Type: `CNAME`
- Name: `scorecard`
- Content: the `status.canonicalHostname` of the `scorecard` HTTPProxy

The canonical hostname is only known after the HTTPProxy is applied.

## Restore drill

Run this on a quiet day. It proves the replica restores into a fresh instance.

1. Confirm history exists: `https://scorecard.datum.net/` shows prior data.
2. Find the instance: `datumctl compute instances --project datum-cloud`.
3. Delete that instance. The Workload's `minReplicas: 1` recreates it.
4. On the new instance, the entrypoint restores `/data/scorecard.db` from GCS
   before `scorecard serve` starts. Check the logs for the restore line.
5. Confirm the same history is visible at `https://scorecard.datum.net/`.

If the restore fails, the entrypoint exits and the instance restarts. It does
not start with an empty database.

## Local development

```sh
make run-dev   # LITESTREAM_DISABLED=1, SCORECARD_AUTH_DISABLED=1, 127.0.0.1:8080
```
