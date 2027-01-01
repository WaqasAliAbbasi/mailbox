# Base images are pinned by digest, so a re-pushed tag can't change what is built; Renovate
# (.github/renovate.json5) moves the digests.
FROM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build
WORKDIR /src
# Modules first: this layer is cached until go.mod or go.sum change.
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY assets/icon-512.png ./assets/
# The commit this image was built from, compiled in and reported by /health so a deploy can wait for the new release.
ARG GIT_SHA=unknown
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.gitSHA=$GIT_SHA" -o /mailbox .

# No shell, no package manager: CA certificates (for iCloud and warden) and the binary. Zoneinfo is compiled in.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /mailbox /mailbox
EXPOSE 3000
ENTRYPOINT ["/mailbox"]
