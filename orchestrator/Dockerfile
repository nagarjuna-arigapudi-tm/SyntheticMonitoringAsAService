# One image for every orchestrator service; the command picks the service:
#   synmon api | scheduler | liaison | reporter | secrets | cost
FROM docker.io/library/golang:1.24 AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download || true
COPY . .
RUN go mod tidy && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/synmon ./cmd/synmon

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/synmon /usr/local/bin/synmon
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/synmon"]
CMD ["api"]
