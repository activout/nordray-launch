# nordray-launch

Deploy a new version of a containerised app without restarting the container.

`nordray-launch` is the container's entrypoint. It owns the public port and runs your app as a child process. CI uploads
the new release to it; it holds new requests, stops the old app, starts the new one and lets the requests through when
the app is healthy. No request fails: they wait, usually for a second or two. A release that does not start is rolled back.

It works with any app that listens on a port and is made of files: .NET, Node, Go, PHP and so on. It is one static binary.

## When to use it

For an app that runs as **one replica with a persistent volume**, for example with SQLite, on a platform such as
[bunny.net Magic Containers](https://bunny.net/magic-containers/?ref=ch5ir79hyc) (affiliate link: Activout gets a
commission, you pay the same price). The old container must then release the volume before the new one can start, which
gives downtime at every deploy.

Don't use it for an app without a volume, or with several replicas:

- The platform can replace those gradually, without downtime and without this.
- An upload reaches one replica only. The others would keep the old release.

nordray-launch refuses uploads when no volume is mounted. It cannot see how many replicas there are, so if each of yours
has its own volume, keep the number at one yourself (minimum and maximum).

## Use in an app

```dockerfile
# The app alone, which CI uploads: docker build --target release --output type=local,dest=release .
FROM scratch AS release
COPY --from=build /app /

FROM mcr.microsoft.com/dotnet/aspnet:11.0
ARG SOURCE_VERSION=dev
ARG LAUNCH_HASH=dev
COPY --from=ghcr.io/activout/nordray-launch:v0.2.0 /nordray-launch /usr/local/bin/
COPY --from=release / /app/release
RUN mkdir -p /data && chown "$APP_UID" /data
ENV SOURCE_VERSION=$SOURCE_VERSION \
    LAUNCH_HASH=$LAUNCH_HASH \
    LAUNCH_REQUIRE=MyApp.dll \
    ASPNETCORE_HTTP_PORTS=8081
USER $APP_UID
EXPOSE 8080
ENTRYPOINT ["nordray-launch", "--", "dotnet", "MyApp.dll"]
```

The command after `--` runs in the release's directory. The app listens on port 8081 through its own setting and answers
`/healthz` with 2xx when it is ready. It gets the environment without the `LAUNCH_*` variables, and `SOURCE_VERSION` is the
commit of the running release. A complete example is in [example](example).

| Variable | Default | Meaning |
| --- | --- | --- |
| `LAUNCH_PORT` | `8080` | The public port |
| `LAUNCH_CHILD_PORT` | `8081` | The app's port |
| `LAUNCH_HEALTH_PATH` | `/healthz` | Answers 2xx when the app is ready |
| `LAUNCH_BUNDLED` | `/app/release` | The release in the image |
| `LAUNCH_DATA` | `/data` | On the volume. Uploads are kept in `releases` below it |
| `LAUNCH_REQUIRE` | | A file that every release must contain. An upload without it is refused before the app is stopped |
| `LAUNCH_CHECK` | | A command that must succeed before the app is stopped, split at spaces |
| `LAUNCH_HASH` | `dev` | Set by CI when it builds the image: identifies everything in it but the app |
| `LAUNCH_IMAGE` | `SOURCE_VERSION` | Identifies the image |
| `LAUNCH_ISSUER` | | The CI system's OIDC issuer, over https, e.g. `https://token.actions.githubusercontent.com` |
| `LAUNCH_AUDIENCE` | | The app's public URL |
| `LAUNCH_REPOSITORY` | | The repository whose jobs may deploy, e.g. `my-org/my-app` |
| `LAUNCH_REF` | | The git ref they must run on, e.g. `refs/heads/main`, or a prefix: `refs/tags/v*` |
| `LAUNCH_RESTART_REF` | `LAUNCH_REF` | The same, for restarts |
| `LAUNCH_START_TIMEOUT` | `60s` | For the app to become healthy |
| `LAUNCH_DRAIN_TIMEOUT` | `3s` | For running requests to finish before the app is told to stop |
| `LAUNCH_STOP_TIMEOUT` | `15s` | From SIGTERM until the app is killed. Give the app a shorter limit of its own |
| `LAUNCH_MAX_BYTES` | `300000000` | The size of a release, both packed and unpacked |
| `LAUNCH_MIN_FREE` | `100000000` | Bytes to leave free on the volume for the app. An upload that needs them is refused |

Uploads are refused until issuer, audience, repository and ref are all set.

## Deploy from CI

The [action](https://github.com/activout/nordray-launch-action) works in GitHub Actions and Forgejo Actions. The job proves who it is with its OIDC token, so no secret is needed:
`permissions: { id-token: write, contents: read }` on GitHub, `enable-openid-connect: true` on Forgejo.

```yaml
- uses: actions/checkout@v7
- id: launch
  uses: activout/nordray-launch-action@v0.2.0
  with:
    step: check
    url: https://app.example.com
    files: Dockerfile global.json
    base-image: mcr.microsoft.com/dotnet/aspnet:11.0

- if: steps.launch.outputs.kind == 'release'
  run: docker build --target release --output type=local,dest=release .
- if: steps.launch.outputs.kind == 'release'
  uses: activout/nordray-launch-action@v0.2.0
  with:
    step: upload
    url: https://app.example.com
    path: release

- if: steps.launch.outputs.kind == 'image'
  run: |
    docker build --build-arg SOURCE_VERSION=${{ github.sha }} --build-arg LAUNCH_HASH=${{ steps.launch.outputs.hash }} -t "$IMAGE" .
    # Push it and move the container to it, as without nordray-launch.
```

`check` compares a hash of `files` and `base-image` with the running container's. If they differ, or if there is no volume
or no room on it, the job deploys a new image, with the platform's own downtime. List every file, apart from the app, that ends up in the image or
decides how it is built. `upload` and `restart` wait until the app has started, and fail the job with the reason if it did not.

The launcher accepts an upload as soon as it is unpacked and starts the release after that, so a slow start is no problem for
a proxy in front of it that limits how long a request may take. Visitors' requests wait during the swap, though, and have that
limit: set `LAUNCH_START_TIMEOUT` well below it. If the container restarts during a deploy, the job fails because the outcome
is unknown. Run it again.

Use the same version of the action and of the launcher in the image. When you come from v0.1.0, whose action was
`activout/nordray-launch@v0.1.0`, change the address and both versions in one commit: newer launchers refuse that action.

## Secrets

Every start runs the whole command again, so a command that loads secrets loads them anew. With
[nordray-vault](https://github.com/activout/nordray-vault):

```dockerfile
ENV LAUNCH_CHECK="nordray-vault -- nordray-launch noop"
ENTRYPOINT ["nordray-launch", "--", "nordray-vault", "--", "dotnet", "MyApp.dll"]
```

`LAUNCH_CHECK` makes sure that the vault can be read while the old app still runs. After changing a secret, run the action
with `step: restart`, for example in a workflow started by hand. Set `LAUNCH_RESTART_REF` to allow that from the main branch when
only tags may deploy: a restart runs no new code.

## Good to know

- **Who can deploy:** the upload runs code in your container. Anyone who can run a workflow on a matching ref in the
  repository can do it, so protect the branch or tag.
- **Open streams lengthen the pause.** Requests that have not finished after `LAUNCH_DRAIN_TIMEOUT` keep running until the app
  ends them during its own shutdown. New requests wait meanwhile. Let the app close its streams soon after SIGTERM.
- **Rolling back does not undo database changes.** If a failed release has already changed the database, the previous one runs
  on the changed one. An app that refuses a newer schema at start then ends the container, again and again. One that refuses it
  later looks healthy but fails. Deploy a corrected release, not an older one: as an upload if the app still answers, otherwise
  `check` chooses an image. To lower the risk, change the schema as late as possible in the start, or only in ways that the
  previous release can live with.
- **A new image wins** over releases uploaded to the one before. When the container restarts with the same image, the last upload
  runs.
- **Disk:** the running release stays on the volume, and a second one while it is being uploaded.
- **Several volumes:** only the one that holds `LAUNCH_DATA` matters here. The app can use the others as it likes.
- An app that dies ends the container, so that the platform restarts it as usual.
- **Client addresses:** the app gets `Forwarded`, `X-Forwarded-*` and `X-Real-IP` exactly as they arrive, on a connection from
  `127.0.0.1`, which some frameworks trust by default. Trust these headers in the app only if the proxy in front of the
  container replaces or removes what visitors send in them.
- Request URLs are never logged.

### When the volume is full

An upload that would leave less than `LAUNCH_MIN_FREE` is refused, and the app keeps running. `check` sees it beforehand
when it can, and then answers `image`: a new image removes the uploads from the volume. That does not help an app whose own
data fills the volume, so make room:

1. **Extend the volume.** Nothing else has to change, and the last upload still runs afterwards. On Magic Containers this
   restarted the container when we tried it, with just under 20 seconds of downtime.
2. **Or add a volume for the releases** and point `LAUNCH_DATA` at it. Deploy a new image in the same change: the uploads on
   the old volume are no longer found, so the container starts the release in its image, which may be much older. Remove
   `releases` from the old volume afterwards.

`GET /_launch/version` is public and shows the hash, the running release, and whether there is a volume
and room for a release on it.
`POST /_launch/release` and `POST /_launch/restart` need the job's token and `Prefer: respond-async`. They answer 202 with a
token for that deploy, and `GET /_launch/status` with it as bearer token answers `{"done":false}` and later how it went. All other requests go to the app unchanged.

## Build and test

```sh
docker build --target test .   # Unit tests, as in CI
example/test/run.sh            # The example in Docker, with a volume and nordray-vault
```

The vault files in `example/test` hold dummy values only.

## License

MIT. See [LICENSE](LICENSE). The image and each release include `THIRD-PARTY-LICENSES`.
