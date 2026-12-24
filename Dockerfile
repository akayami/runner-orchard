FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
RUN apk add --no-cache ca-certificates
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
# Set by BuildKit for each platform. A default here would replace that value and
# put the same architecture into every image.
ARG TARGETOS
ARG TARGETARCH
# Release tag or dev+<sha>, shown in the console footer and /api/state.
ARG VERSION=
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOMAXPROCS=2 go build -p 2 -trimpath -ldflags="-s -w -X github.com/akayami/runner-orchard/internal/version.Version=${VERSION}" -o /orchard ./cmd/orchard
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /orchard /orchard
COPY LICENSE THIRD_PARTY_NOTICES.md /licenses/
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/orchard"]
CMD ["serve", "-config", "/config/server.json"]
