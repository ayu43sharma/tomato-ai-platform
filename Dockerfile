FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /tomato ./cmd/tomato

FROM debian:bookworm-slim
ARG ORT=1.31.0
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl redis-server \
 && curl -fsSL -o /tmp/ort.tgz https://github.com/microsoft/onnxruntime/releases/download/v${ORT}/onnxruntime-linux-x64-${ORT}.tgz \
 && echo "cc5c72baf5ae5c8238a6841f0897227be2d02826b9cf98eaf02fdefaeeb03a57  /tmp/ort.tgz" | sha256sum -c - \
 && tar xzf /tmp/ort.tgz -C /tmp && cp /tmp/onnxruntime-linux-x64-${ORT}/lib/libonnxruntime.so.${ORT} /usr/local/lib/libonnxruntime.so \
 && rm -rf /tmp/ort.tgz /tmp/onnxruntime-* && apt-get purge -y curl && apt-get autoremove -y && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=build /tomato /usr/local/bin/tomato
COPY assets assets
COPY config config
COPY scripts/entrypoint.sh /usr/local/bin/entrypoint.sh
ENV ORT_LIB=/usr/local/lib/libonnxruntime.so PORT=8080
EXPOSE 8080
USER nobody
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
CMD ["all"]
