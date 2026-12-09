# Built in Azure by ACR Tasks:  az acr build -r <acr> -t azsandbox-mcp:<tag> .
# (see deploy/deploy.ps1). No local Docker, Go or ko needed.

# --- build stage: official Go image, fully static binary --------------------
FROM golang:1 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /server ./cmd/server

# --- runtime stage: tiny distroless image, runs as non-root -----------------
FROM gcr.io/distroless/static:nonroot
COPY --from=build /server /server
EXPOSE 8080
ENTRYPOINT ["/server"]
