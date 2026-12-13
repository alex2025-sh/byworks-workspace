# Build: docker build -t request-gift plugins/request-gift/server
FROM golang:1.26.12 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/request-gift ./cmd/request-gift

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/request-gift /request-gift
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/request-gift"]
