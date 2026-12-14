// This example lives in its OWN Go module — deliberately separate from the
// root library module. The example wires a real OpenTelemetry SDK + exporter,
// which means it imports go.opentelemetry.io/otel/sdk/... . If a non-test
// main.go in the ROOT module imported the SDK, the SDK would land in the
// library's non-test dependency graph and break the API-only boundary (OBS-04).
// Keeping the example in a nested module with a `replace` to the local checkout
// keeps `go list -deps ./...` on the library clean while still demonstrating a
// full, runnable host wiring.
//
// Versions MATCH the library's otel pin. DEC-P17-otel-pin originally held OTel
// at v1.40.0 to keep the old Go floor; it was lifted to v1.48.0 (2026-12) to
// close GO-2026-6974, whose fix (v1.47.0+) requires Go 1.26 — the module floor
// was raised to 1.26.0 at the same time.
module github.com/ppcavalcante/flow-orchestrator/examples/12-observability

go 1.26.0

replace github.com/ppcavalcante/flow-orchestrator => ../..

require (
	github.com/ppcavalcante/flow-orchestrator v0.0.0-00010101000000-000000000000
	go.opentelemetry.io/otel/exporters/stdout/stdoutmetric v1.48.0
	go.opentelemetry.io/otel/sdk/metric v1.48.0
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/google/flatbuffers v25.2.10+incompatible // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v1.0.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/otel v1.48.0 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	go.opentelemetry.io/otel/metric v1.48.0 // indirect
	go.opentelemetry.io/otel/sdk v1.48.0 // indirect
	go.opentelemetry.io/otel/trace v1.48.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	modernc.org/libc v1.73.4 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
	modernc.org/sqlite v1.53.0 // indirect
)
