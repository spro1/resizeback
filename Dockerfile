# Built on the build machine's own architecture and cross-compiled, so multi-arch builds stay fast.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /out/ ./cmd/...

FROM alpine:3.22
# The operator clones and pushes with the git CLI.
RUN apk add --no-cache git ca-certificates
COPY --from=build /out/operator /out/resizeback /usr/local/bin/
ENV HOME=/tmp
USER 65532:65532
ENTRYPOINT ["operator"]
