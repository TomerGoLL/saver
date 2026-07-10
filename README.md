# Image Saver

Image Saver is a local web app for downloading one platform from a multi-platform container image as a Docker-compatible archive.

The backend talks directly to OCI/Docker registries with `go-containerregistry`, so the selected image platform does not need to match the machine running Image Saver. No Docker socket or local container daemon is required.

## Run with Docker

Build and start the app:

```sh
docker build -t saver .
docker run --rm -p 127.0.0.1:8080:8080 saver
```

Open <http://127.0.0.1:8080>, enter an image such as `ubuntu:24.04`, inspect it, select a platform, and download the archive.

Import the result with:

```sh
docker load --input ubuntu-24.04-linux-arm64-v8.tar
```

Bind the port to `127.0.0.1`. Image Saver is intended as a trusted local tool, not a public multi-user service.

## Local development

Requirements:

- Go 1.26.5, or a Go installation with automatic toolchain downloads enabled

Run the server:

```sh
go run .
```

Open <http://127.0.0.1:8080>.

Run tests:

```sh
go test ./...
```

Configuration:

| Variable | Default | Description |
| --- | --- | --- |
| `SAVER_ADDRESS` | `127.0.0.1:8080` locally; `:8080` in the image | HTTP listen address |
| `SAVER_MAX_DOWNLOADS` | `2` | Maximum simultaneous archive streams |
| `SAVER_DOWNLOAD_TIMEOUT` | `1h` | Maximum duration of one archive download |
| `SAVER_SHUTDOWN_TIMEOUT` | `30s` | Grace period for active requests after SIGINT or SIGTERM |

Invalid non-empty configuration values stop the application with an error instead of silently falling back to defaults. The container healthcheck uses the port from `SAVER_ADDRESS`; wildcard listen hosts are checked through `127.0.0.1`.

## Frontend

The frontend is intentionally small:

- static `web/index.html`
- htmx for form-driven interactions
- plain CSS in `web/assets/app.css`
- a small `web/assets/app.js` for auth-field display and dark mode

There is no React, Vite app, browser storage, analytics, or download history.

There is no Node, pnpm, Tailwind, or frontend build step. htmx is committed as `web/assets/htmx.min.js`.

## Registry authentication

The authentication panel supports:

- anonymous registry access
- username plus password or personal access token
- direct bearer token

Credentials are sent only with inspect and download-preparation requests. They remain in browser and server memory while needed, are never written to disk, and are removed when the single-use download starts or expires after 60 seconds.

Image Saver accepts Docker Hub shorthand, fully qualified registry references, tags, and digests. Registries use normal certificate-verified HTTPS. There is no insecure-registry or custom-CA toggle.

## Download behavior

- Registry indexes determine the OS, architecture, variant, and OS-version choices displayed.
- Downloads are pinned to the inspected root and child manifest digests, so a mutable tag cannot silently change between inspection and download.
- Archives stream directly from registry to browser without storing the complete image in memory or on disk.
- The browser receives the expected archive length when it can be calculated. Failed upstream transfers therefore appear as incomplete downloads.
- A download may run for at most one hour by default. This bound is configurable with `SAVER_DOWNLOAD_TIMEOUT`.
- Download links are random, single-use, memory-only tokens that expire after 60 seconds.

On SIGINT or SIGTERM, Image Saver stops accepting new connections and gives active requests 30 seconds to finish before forcing shutdown. This grace period is separate from the per-download limit.

## Troubleshooting

**Authentication required or access denied**

Use the registry username together with its password or access token. GitHub Container Registry generally expects the account name as the username and a package-enabled token as the secret.

**No runnable platforms found**

The reference may point to an OCI artifact, signature, attestation, or another non-container manifest. Image Saver lists only runnable image platforms.

**Download stops before completion**

The registry connection failed after streaming began. Delete the partial archive and try again; resumable downloads are not supported.

**Plain HTTP or self-signed registry**

These registries are intentionally unsupported in this version. Use a registry endpoint with a certificate trusted by the Image Saver container or host.
