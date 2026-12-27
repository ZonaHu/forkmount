# One image for both services: virtax runs `forkmount serve` on the workers and `forkmount guest` in the machines.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

FROM scratch AS forkmount
COPY --from=build /out/forkmount /forkmount
ENTRYPOINT ["/forkmount"]
CMD ["serve"]

# What the tests and the demo run in machines.
FROM python:3.13-slim AS tools
COPY --from=build /out/ledger /out/bench /usr/local/bin/
CMD ["sleep", "infinity"]

FROM forkmount
