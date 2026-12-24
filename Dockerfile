FROM --platform=$BUILDPLATFORM golang:1.27 AS source
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./

# CI runs the tests with `docker build --target test .`.
FROM source AS test
RUN test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...

FROM source AS build
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /nordray-launch .
# The license texts of Go and of every module compiled into the binary, shipped next to it.
RUN { echo "== Go"; cat "$(go env GOROOT)/LICENSE"; \
      go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' . | sort -u | \
      while read -r module dir; do echo; echo "== $module"; cat "$dir"/LICENSE* || exit 1; done; } > /THIRD-PARTY-LICENSES

# Apps copy the binary: COPY --from=ghcr.io/activout/nordray-launch:<version> /nordray-launch /usr/local/bin/
FROM scratch
COPY --from=build /nordray-launch /nordray-launch
COPY --from=build /THIRD-PARTY-LICENSES /THIRD-PARTY-LICENSES
ENTRYPOINT ["/nordray-launch"]
