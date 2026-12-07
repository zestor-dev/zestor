// Test-only module, built through go.work: it runs the shared suite through
// the remote client against the SQLite and Postgres backends, without making
// the remote module depend on either driver.
module github.com/zestor-dev/zestor/remote/conformance

go 1.26.0

require (
	github.com/zestor-dev/zestor v0.0.5-0.20261126093621-b932d21d159e
	github.com/zestor-dev/zestor/codec v0.0.0-20261130064628-e9000ff3c1fb
	github.com/zestor-dev/zestor/remote v0.0.0-20261130064628-e9000ff3c1fb
	github.com/zestor-dev/zestor/store/postgres v0.0.0-20261130064628-e9000ff3c1fb
	github.com/zestor-dev/zestor/store/sqlite v0.0.0-20261130064628-e9000ff3c1fb
)

require (
	connectrpc.com/connect v1.21.1 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.13.0 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	go.yaml.in/yaml/v2 v2.4.5 // indirect
	golang.org/x/sync v0.24.0 // indirect
	golang.org/x/sys v0.49.0 // indirect
	golang.org/x/text v0.41.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
	modernc.org/sqlite v1.62.0 // indirect
)
