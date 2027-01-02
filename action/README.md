# Nordray Launch action

Deploys a new version of a containerised app without restarting the container, from GitHub Actions or Forgejo Actions. It is
the client of [nordray-launch](https://github.com/activout/nordray-launch), which must be the entrypoint of your container:
start there. It is meant for an app that runs as one replica with a persistent volume.

The job proves who it is with its OIDC token, so no secret is needed.

```yaml
permissions:
  contents: read
  id-token: write # On Forgejo instead, in the job: enable-openid-connect: true

steps:
  - uses: actions/checkout@v7
  - id: launch
    uses: activout/nordray-launch-action@v0.2.0 # On Forgejo: https://github.com/activout/nordray-launch-action@v0.2.0
    with:
      step: check
      url: https://app.example.com
      files: Dockerfile
  - if: steps.launch.outputs.kind == 'release'
    run: docker build --target release --output type=local,dest=release .
  - if: steps.launch.outputs.kind == 'release'
    uses: activout/nordray-launch-action@v0.2.0
    with:
      step: upload
      url: https://app.example.com
      path: release
  # When kind is image: build an image with LAUNCH_HASH=${{ steps.launch.outputs.hash }} and deploy it as usual.
```

| Step | |
| --- | --- |
| `check` | Is uploading a release enough, or is a new image needed? Sets the outputs `kind` (`release` or `image`) and `hash` |
| `upload` | Uploads the release, waits until it runs, and fails with the reason if it does not start |
| `restart` | Restarts the running release, so that it reads its secrets anew |

| Input | Default | |
| --- | --- | --- |
| `step` | | `check`, `upload` or `restart` |
| `url` | | The app's public URL, which is also its `LAUNCH_AUDIENCE` |
| `files` | `Dockerfile` | For `check`: the files, apart from the app, that the image is built from |
| `base-image` | | For `check`: the image's base image. A new version of it then gives a new image |
| `path` | `release` | For `upload`: the directory with the release |

**Use the same version as the launcher in your image**, and change both in one commit. Each tag here belongs to the release of
nordray-launch with the same name, and there is no tag that follows the latest version.

The runner needs `bash`, `curl`, `jq`, `tar` and `sha256sum`, and Docker for `base-image`.

This repository is published from `action/` in [activout/nordray-launch](https://github.com/activout/nordray-launch). Open issues
and pull requests there.
