# CLAUDE.md

Read [README.md](README.md) first.

- This repository is public. Never commit details about where it is deployed, or a secret.
- Changes go through a pull request; `check` must pass. Dependabot keeps Go modules, Actions and Docker updated.
- Never push `v*` tags: a `v*` tag publishes the image and a release. Only maintainers tag releases.
- Keep it free of knowledge about any language or framework. An app is a command, a port and a health path.
- Never log a request's URL or a token, and never return a job's token.
