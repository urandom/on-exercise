# Build stage: compile a static binary.
FROM golang:1.27 AS build

WORKDIR /src

# Download dependencies first so this layer is cached until go.mod/go.sum
# change. go.sum is optional: the module has no dependencies yet.
COPY go.mod ./
RUN go mod download

COPY . .
# CGO off gives a static binary that runs on the distroless static image.
# -trimpath and -ldflags "-s -w" drop local paths and debug info.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/reconcile ./cmd/app

# Runtime stage: no shell, no package manager, runs as UID 65532.
FROM gcr.io/distroless/static-debian13:nonroot

COPY --from=build /out/reconcile /reconcile
# The policy is version-controlled with the reconciler, so it ships in the
# image. The app state is deployment data and is mounted at run time.
COPY policy.json /etc/reconcile/policy.json
COPY demo/app.json /etc/reconcile/state/app.json

USER nonroot:nonroot
ENTRYPOINT ["/reconcile"]
