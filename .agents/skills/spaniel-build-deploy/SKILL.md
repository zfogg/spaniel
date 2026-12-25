---
name: spaniel-build-deploy
description: Build, test, and deploy Spaniel from a Windows or Manjaro workstation via GitHub Actions, GHCR, and Pi5 WUD. Use for Spaniel implementation, image verification, or rollout requests.
---

# Spaniel build and WUD deployment

Spaniel's primary development environment is this checkout on the local Windows or Manjaro workstation. Edit and test here first (`make test`, `make build`, `make run`, `make dev`, and local Docker builds/runs).

## Local verification

- Keep unrelated changes intact. Run the relevant tests (`make test`, or the narrowest relevant packages plus `make lint-go`).
- Build and verify the local Docker image before pushing when validating container behavior:
  `docker build -t ghcr.io/zfogg/spaniel:latest .`
- To test against a local consumer stack (for example `~/src/zdirstat` or `~/src/spaniel`), recreate only its `spaniel` service:
  `docker compose up -d --no-deps --force-recreate spaniel`
  Do not run `docker compose down`, remove persistent telemetry volumes, or alter ports/environment.
- Verify the container is running and healthy, inspect recent logs and CPU/memory usage (`docker stats --no-stream`), and query `/api/health`.

## Production / fleet deployment via GitHub Actions + WUD

Spaniel images are built and published by `.github/workflows/release.yml` on every push to `main` (native `linux/amd64` and `linux/arm64` runners publishing the multi-arch `ghcr.io/zfogg/spaniel:latest` manifest).

1. Commit verified changes and push to `main` (`git push origin main`).
2. Wait for the `release` GitHub Actions workflow on `main` to build and push the multi-arch `ghcr.io/zfogg/spaniel:latest` manifest to GHCR.
3. Pi5's WUD (`stonkpile-wud` at `http://pi5:3309`, configured in `~/src/pi5/opt/wud/pi5/compose.yaml`) watches:
   - `pi5` (`stonkpile`)
   - `twopal` (`100.120.22.102:23750`, e.g. `zdirstat`)
   - `beagleplay` (`100.78.9.52:23750`, `stonkpile`)
   Containers with `wud.trigger.docker.automated.enabled: "true"` are updated automatically; others can be triggered via `docker.manual` in the WUD dashboard.
4. Do not expose credentials, environment-file contents, or telemetry payloads.
