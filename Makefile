test:
	go vet ./... && go test ./...
deps:
	mkdir -p third_party && curl -fsSL https://github.com/microsoft/onnxruntime/releases/download/v1.31.0/onnxruntime-linux-x64-1.31.0.tgz | tar xz -C third_party && cp third_party/onnxruntime-linux-x64-1.31.0/lib/libonnxruntime.so.1.31.0 third_party/libonnxruntime.so
run:
	go run ./cmd/tomato all
