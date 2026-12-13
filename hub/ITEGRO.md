# Deploy Argus on Itegro

Use [docker-compose.yml](docker-compose.yml) for Coolify. The dashboard and its
SQLite database come from upstream Argus at 244b9ce. The CLI stays on 0.6.0.
The image includes a separate Cloudflare Access proxy. Only the proxy listens
on port 8080. Argus listens on loopback in the same network namespace.

1. Back up the old service configuration and volume. Keep the image tag
   `sha-25b2346` and the old volume for rollback. Argus starts with a new volume.
   The old JSON history and enrollment tokens stay with the old hub.
2. Pin `HUB_IMAGE_TAG` to the new published SHA tag. Keep the existing Access
   team and application audience. Route the hostname to port 8080 on `hub`.
   Keep the two services together. Recreate both when changing the image.
3. Keep Cloudflare Access on the dashboard. Exempt only the exact report route
   from browser login. Retire the old install route. The proxy forwards report
   POSTs with their bearer tokens. Argus checks the machine ID and token.
4. Check that both containers are healthy. Open the dashboard through Access.
   Verify that a signed-out request requires login and a report without a token
   returns 401. Confirm the deployment preserved the shared network namespace.
5. Register each existing Rig ID through **Connect machine**. Download its worker
   token once. Follow the [configuration instructions](https://github.com/Itegro-GmbH/rig).
   Reports work without a worker daemon. Do not start a worker or issue submitter
   credentials for this rollout.
6. Verify a fresh report after sync and again after the next timer run.
   Back up the Argus volume with a consistent SQLite snapshot.

If a check fails, pause the timers. Restore the previous Compose configuration,
image and volume together. Restore matching CLI, checkout and enrollment backups
on each migrated machine before resuming the old timers.

## Connect CLIProxy

CLIProxy runs on another server behind its own Access application, which
accepts a service token for the model API. Argus reads the model list through
that application and receives call measurements from the observer plugin.

1. Deploy CLIProxy from `ghcr.io/itegro-gmbh/cliproxy-argus`. It is the official
   8.1.23 image with the observer at `/CLIProxyAPI/plugins/rig-hub.so`. Enable
   `plugins` with the `rig-hub` entry. Set `RIG_HUB_URL` to the Argus origin and
   `RIG_HUB_OBSERVER_TOKEN_FILE` to a private file holding the observer token.
2. Give Argus its own CLIProxy API key and its own Access service token, allowed
   by a separate policy on the CLIProxy application. Set `router.keyFile`,
   `router.observerTokenFile` and `router.access` with `clientIdFile` and
   `clientSecretFile` in `HUB_SETTINGS`. `turnstash.access` works the same way.
3. Exempt only `POST /api/router/observe` on the Argus hostname from browser
   login, like the report route. The proxy forwards it with its bearer token, and
   Argus accepts only the observer token there.
4. Open **Router**. Check the model list, the observer heartbeat and a recent call.
