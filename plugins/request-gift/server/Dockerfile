# Build: docker build -t request-gift plugins/request-gift/server
# The image holds two binaries: /request-gift (default) and /mock-external
# (mock ITSM + VIP OPS for test environments, see deploy/test).
FROM golang:1.26.12 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/request-gift ./cmd/request-gift \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mock-external ./cmd/mock-external

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/request-gift /request-gift
COPY --from=build /out/mock-external /mock-external
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/request-gift"]
