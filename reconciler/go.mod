module github.com/ngicks/go-overwatch/reconciler

go 1.26.0

require (
	github.com/jackc/pgx/v5 v5.10.0
	github.com/ngicks/go-common/contextkey v0.3.0
	github.com/ngicks/go-overwatch/overwatch v0.0.0
	github.com/spf13/cobra v1.10.2
	google.golang.org/grpc v1.81.1
)

require (
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	github.com/spf13/pflag v1.0.9 // indirect
	golang.org/x/net v0.51.0 // indirect
	golang.org/x/sync v0.21.0 // indirect
	golang.org/x/sys v0.46.0 // indirect
	golang.org/x/text v0.34.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260226221140-a57be14db171 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
)

// Mono-repo: the overwatch module lives in this repo and is not published
// independently yet. The replace lets the reconciler build in plain module mode
// (CI, linters, external readers) without a tag; go.work covers in-repo dev.
// At release time, drop this and pin a tagged overwatch version.
replace github.com/ngicks/go-overwatch/overwatch => ../overwatch
