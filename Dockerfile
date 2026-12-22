FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal ./internal
COPY cmd ./cmd
RUN CGO_ENABLED=0 go build -trimpath -o /normalizer ./cmd/normalizer

FROM alpine:3.23.2
COPY --from=build /normalizer /normalizer
USER 65532:65532
ENTRYPOINT ["/normalizer"]
