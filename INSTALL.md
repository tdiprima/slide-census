# Installation and configuration

[Back to README](README.md)

`slidecensus` is a single static Go binary with no OpenSlide, cgo or Python dependencies. Deploy it on a node that can access the lab storage.

## Build and deploy

Building needs Go 1.26 or newer. The binary itself needs nothing.

| Build on | Command | Output | Run it on |
|---|---|---|---|
| Linux (e.g. Ubuntu) | `make build` | `bin/slidecensus` | the same machine |
| macOS | `make build` | `bin/slidecensus` | the same Mac |
| macOS, for Linux servers | `make linux` | `bin/slidecensus-linux-amd64`, `bin/slidecensus-linux-arm64` | Intel/AMD (`amd64`) or ARM (`arm64`) Linux |

`make build` targets the machine it runs on. There is no `ubuntu` target:
on Ubuntu, use `make build`. To deploy a binary built on a Mac, copy it to the
server:

```sh
make linux
scp bin/slidecensus-linux-amd64 user@server:/opt/slidecensus/slidecensus
```

Run `uname -m` on the server to pick the binary: `x86_64` needs `amd64`, and
`aarch64` needs `arm64`.

Put the binary in its own folder, such as `/opt/slidecensus/`. The database
(`slidecensus.db`) and reports (`slidecensus-report/`) are created next to it.

Ensure the binary is on your PATH, or invoke it by its full path. The installation directory must be writable for the default database and reports.

## Configure object storage

For uploads, configure credentials using the standard AWS credential chain. For example:

```sh
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=...
```

Use your actual credentials in place of the placeholders. Inventory-only runs do not require S3 credentials.

Flags may go before or after the roots. Push settings can also come from
`SLIDECENSUS_ENDPOINT`, `SLIDECENSUS_BUCKET`, `SLIDECENSUS_PREFIX`,
`SLIDECENSUS_REGION` and `SLIDECENSUS_PUBLIC_URL`. Credentials come from the
standard AWS chain (env vars, `AWS_PROFILE`, `~/.aws/credentials`).

See [TECHNICAL.md](TECHNICAL.md) for destination settings and advanced options.
