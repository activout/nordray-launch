ARG LAUNCH=ghcr.io/activout/nordray-launch:v0.1.0
FROM ${LAUNCH} AS launch

# The app alone, which CI uploads: docker build --target release --output type=local,dest=release .
FROM scratch AS release
COPY app/ /

FROM node:26-alpine
ARG SOURCE_VERSION=dev
ARG LAUNCH_HASH=dev
COPY --from=launch /nordray-launch /usr/local/bin/
COPY --from=ghcr.io/activout/nordray-vault:v0.1.1 /nordray-vault /usr/local/bin/
COPY --from=release / /app/release
RUN mkdir /data && chown node /data
ENV SOURCE_VERSION=$SOURCE_VERSION \
    LAUNCH_HASH=$LAUNCH_HASH \
    LAUNCH_REQUIRE=server.mjs \
    PORT=8081
USER node
EXPOSE 8080
ENTRYPOINT ["nordray-launch", "--", "nordray-vault", "--", "node", "server.mjs"]
