package cli

// Version is the build version `teuet version` prints. It is stamped at build
// time via `-ldflags "-X github.com/teuet/teuet/internal/cli.Version=..."`
// (see the `cross` and `build` Makefile targets) and defaults to "dev" when
// the binary was built without that flag, e.g. a plain `go build`.
var Version = "dev"
