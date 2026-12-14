<div align="center">
  <h1>Armorial Cupbearer</h1>
  <p><strong>Controlled releases, from staging to health.</strong></p>
  <p><a href="./README.zh-CN.md">简体中文</a></p>
</div>

Armorial Cupbearer delivers and deploys Armorial services through a bare-metal-first control path. It combines artifact staging, symlink activation, health and smoke checks, rollback, and a supervised Cupbearer WebUI for operators.

## Why Armorial Cupbearer

- **Stage with checksums.** A checksum-based staging path prepares artifact files before activation.
- **Distribute signed releases.** Grail uploads locally built artifacts to a Cupbearer origin. Downstream Cupbearer mirrors can relay them, and either node can deploy through Tinyvisor.
- **Activate and verify.** Symlink switching is followed by health and optional smoke checks, with rollback for failed bare-metal changes.
- **Gate risky work.** Graded preflight and credential references surface blockers without placing secret values in manifests.
- **Resume initialization.** Resumable bootstrap and the supervised Cupbearer WebUI reduce repeated first-run work.
- **Roll back containers by digest.** Managed-container rollback targets the recorded image digest rather than a movable tag.

## Learn more

- [Armorial Cupbearer on Docker Hub](https://hub.docker.com/r/limeight/ha-cupbearer) — published container image
- [Armorial Cupbearer on GitHub](https://github.com/CoreMatch/Cupbearer) — canonical source repository
- [Signed distribution and local Docker verification](design/grail-legacy-merge.md) — origin and mirror configuration, deployment flow, and observed results (in Chinese)
- [Armorial Cupbearer API contract](https://github.com/CoreMatch/MC-Contract/blob/main/docs/api/openapi/ha-cupbearer.yaml) — versioned delivery surface
- [Cupbearer WebUI](https://github.com/CoreMatch/Cupbearer-WebUI) — operator console

## Panel deployment

Install the [HA Service Guard plugin](https://github.com/CoreMatch/Cupbearer-aaPanel) and set its `lifecycle_root` to the local installation root. Use the [production topology example](deploy/config/panel-production-topology.example.yaml) to configure the panel projects, then provide the target instance's domains, manifest scan roots and Grail registrations. Set the Grail trust anchor in Cupbearer's credentials.

Copy the [rollout plan example](deploy/config/panel-rollout.example.json) into a private file and fill in the signed release versions and public URLs. From the panel host, run:

```sh
python3 deploy/scripts/panel-rollout.py --base-url http://127.0.0.1:2700 rollout.json
```

The command reads `CUPBEARER_DEPLOY_TOKEN` from the environment. If the plan includes `panel_runtime_access`, run it with permission to set the runtime group on the generated files under the dedicated installation root. The panel provisioner registers native Go projects, including HTTP domain mapping. Entries in the optional `static_sites` list create static sites before services start. Set the site root to the producer's output directory, for example SDKHandler's `build.artifacts_dir`. Leave the list empty if the frontend is hosted elsewhere.

Use `certificates` to import local full-chain and private-key PEM files after deploying the projects. Map each pair to its domains. A certificate must cover all aliases on every targeted site. The plugin verifies the certificate served by the local Nginx listener; the optional `https_probes` then verify public DNS, trust and HTTP responses. Existing certificates and ACME-managed sites are preserved. Store the private key separately from the rollout plan and set up DNS before running public probes.

For subsequent releases, the [reusable CI workflow](.github/workflows/panel-ci.yml) builds and publishes a signed release, then waits for Cupbearer to confirm that exact version is active. Configure the caller's `cupbearer-ci` environment with `GRAIL_URL` and `CUPBEARER_URL` variables and the corresponding `GRAIL_PUBLISH_TOKEN` and `CUPBEARER_DEPLOY_TOKEN` secrets. The deployment runner uses the `cupbearer-deploy` label and needs Grail, curl and jq.

## Local build and tests

Run `go test ./...` and `go build -o cupbearer .` from the repository root with the Go version in [go.mod](go.mod). The binary reads `config.yaml` from its working directory. Use the [bare-metal example](deploy/config/ha-cupbearer.baremetal.example.yaml) as a starting point for a separate test installation.

## Boundary

Signed distribution and deploy-time staging verify artifact digests. The legacy `/api/v1/artifacts` endpoint serves local files directly. Container triggers require an explicit rollback. The current production path uses direct atomic swaps.

## License

[AGPL-3.0](LICENSE)
