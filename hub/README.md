# aqt-rig hub

The server that machines report their aqt-rig status to. It lists every enrolled machine with its
health, hands out the command that enrolls a new one, and takes the reports that
[`docs/spec.md`](../docs/spec.md#report) defines: after every `init`, `sync`, `apply` and `upgrade`,
a machine POSTs its `status --json` with its own bearer token.

One container, no database server: the hub keeps its state in one JSON file in `/data`.

## What it shows

| Health | When |
| --- | --- |
| `failing` | sync stopped (conflict, blocked, error), apply failed or could not run, aqt-rig could not collect its status, or the report names another machine than its token's |
| `silent` | no report for three sync intervals (three hours by default): the machine is off, offline, or its timer does not run |
| `attention` | the machine runs, but something needs a person: pushing own skills fails, files in the way, the timer off or outdated, linger off, an extension failed, a failed upgrade, templates waiting for values |
| `waiting` | added, and no report yet |
| `ok` | nothing to do |

Each machine's page shows the reasons, the last 50 reports and the last `status --json`.

A machine in the hub is one account on one computer, since aqt-rig sets up one home folder. Name
it so: `devbox-vincent`, `mbp-vincent`.

## Enrolling a machine

1. In the hub: **Add machine**, with an id and, optionally, the profile `init` applies.
2. The hub shows a command once. Run it on the machine, as the account aqt-rig sets up:

   ```sh
   curl -fsSL https://hub.example/install/<code> | sh
   ```

   It installs the pinned aqt-rig release into `~/.local/bin`, checked against the release's
   `checksums.txt`, and runs
   `aqt-rig init --id <id> --report-url <hub>/api/report --report-token-file <file> --install-tools auto [--profile <p>] <config repo>`.
   `init` writes `machine.yaml` and `report.token` itself and sends its first report. A config
   repo that needs a login, such as a private GitHub repo, needs it first:
   `gh auth login`, then `gh auth setup-git`. The script stops with that hint when git cannot read
   the repo, and refuses to run as root.
3. The command works for 24 hours or until the machine's first report. Each fetch makes a new
   token and the one before stops working, so a run that failed half way can simply run again.
   **New install command** on the machine's page makes a new one, for example to move the
   machine's token after a reinstall.

**Remove** stops the hub from taking the machine's reports. aqt-rig keeps running on the machine;
to stop its reports there, remove `report` from `~/.config/aqt-rig/machine.yaml`.

## Configuration

| Variable | Default | |
| --- | --- | --- |
| `AQT_RIG_HUB_PUBLIC_URL` | (required) | Where people and machines reach the hub, such as `https://rig.example`. https, or http only to localhost, since aqt-rig reports only over https to another machine |
| `AQT_RIG_HUB_CONFIG_REPO` | (required) | The git URL the install script runs `init` with |
| `AQT_RIG_HUB_GITHUB_CLIENT_ID`, `AQT_RIG_HUB_GITHUB_CLIENT_SECRET` | (required) | A GitHub OAuth app (Settings → Developer settings → OAuth Apps) whose callback URL is `<public URL>/auth/callback` |
| `AQT_RIG_HUB_GITHUB_USERS` | | GitHub logins that may log in, separated by commas |
| `AQT_RIG_HUB_GITHUB_ORG` | | An organization whose active members may log in. The login then asks for `read:org`. An organization that restricts OAuth apps must approve the app first |
| `AQT_RIG_HUB_AQT_RIG_VERSION` | `0.3.1` | The aqt-rig release the install script installs |
| `AQT_RIG_HUB_RELEASES` | `https://github.com/Aquitano/aqt-rig/releases/download` | Where the releases are, one folder per `v<version>` |
| `AQT_RIG_HUB_ADDR` | `:8080` | Where the hub listens |
| `AQT_RIG_HUB_DATA` | `/data` | The folder for `hub.json` and `session.key` |
| `AQT_RIG_HUB_NO_LOGIN` | | `1` lets anyone in. Only with an `ADDR` on a loopback address, for trying the hub on one machine |

At least one of `GITHUB_USERS` and `GITHUB_ORG` must be set, or any GitHub account could log in.
The hub lists every missing or wrong variable when it refuses to start.

## Running it

The image is `ghcr.io/itegro-gmbh/aqt-rig-hub`, built for amd64 and arm64 by
[`.github/workflows/hub.yml`](../.github/workflows/hub.yml): `:main` and `:sha-<commit>` from
`main`, `:<version>` from a `hub-v<version>` tag. Pin a `sha-` or version tag in production.

[`docker-compose.yml`](docker-compose.yml) runs it with a volume for `/data`. Put it behind a proxy
that terminates TLS, such as Coolify's Traefik, at the public URL. Back up the volume: it holds the
machines, their token hashes and the history.

Locally, without Docker and without a login:

```sh
AQT_RIG_HUB_ADDR=127.0.0.1:8080 AQT_RIG_HUB_DATA=./hub-data AQT_RIG_HUB_NO_LOGIN=1 \
AQT_RIG_HUB_PUBLIC_URL=http://127.0.0.1:8080 AQT_RIG_HUB_CONFIG_REPO=https://github.com/you/rig.git \
go run ./cmd/aqt-rig-hub
```

`aqt-rig-hub healthcheck` asks the hub on this machine whether it answers; the image uses it as its
health check.

## Security

- Report tokens and install codes are 256-bit random values. The hub stores only their SHA-256.
  The token appears once, in the install script, and lives on the machine in `report.token`
  (mode 600).
- People log in with GitHub. The hub keeps no GitHub token: it asks GitHub who logged in and
  whether they may, and then drops it. The session is a signed cookie for 12 hours, and every form
  carries a token bound to it.
- `/api/report`, `/install/<code>` and `/healthz` need no login: the token or the code is the
  credential. Put no login proxy such as Cloudflare Access in front of them, since aqt-rig cannot
  pass one.
- A report body may be up to 1 MiB. A report whose `machine.id` differs from its token's machine
  is saved and shown as failing, since it means the token was copied to another machine.

## Not yet

- Assigning profiles from the hub, which would commit `machines.yaml` to the config repo (see
  [Profile assignment](../docs/spec.md) in the spec). Until then, edit `machines.yaml` by hand.
- Notifications when a machine fails or goes silent.

## Code

`cmd/aqt-rig-hub` starts it; `internal/hub` is the server. It reads reports with aqt-rig's own
`internal/status` types, so a change to the report that breaks the hub fails its tests. The hub
lives in the Itegro fork of aqt-rig, in its own folders, so that changes from upstream merge
without conflicts.
