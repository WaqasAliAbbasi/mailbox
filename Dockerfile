FROM golang:1.27.4-bookworm AS build
WORKDIR /src
# Modules first: this layer is cached until go.mod or go.sum change.
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
# The commit this image was built from, compiled in and reported by /health so a deploy can wait for the new release.
ARG GIT_SHA=unknown
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.gitSHA=$GIT_SHA" -o /mailbox .

# No shell, no package manager: CA certificates (for iCloud and warden) and the binary. Zoneinfo is compiled in.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /mailbox /mailbox
EXPOSE 3000
ENTRYPOINT ["/mailbox"]
