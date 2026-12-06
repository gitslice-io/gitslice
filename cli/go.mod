module gitslice.io/gitslice/cli

go 1.24

require (
	github.com/bmatcuk/doublestar/v4 v4.10.0
	github.com/itchyny/gojq v0.12.17
	github.com/peterh/liner v1.2.2
	github.com/spf13/cobra v1.10.2
	github.com/spf13/pflag v1.0.9
	gitslice.io/gitslice/client v0.1.0
	gitslice.io/gitslice/client/fusefs v0.1.0
	gitslice.io/gitslice/client/nfsfs v0.1.0
	gitslice.io/gitslice/contracts v0.1.0
	gitslice.io/gitslice/core v0.1.0
	gitslice.io/gitslice/proto v0.1.0
	golang.org/x/net v0.28.0
	golang.org/x/sync v0.12.0
	golang.org/x/sys v0.28.0
	golang.org/x/term v0.25.0
	google.golang.org/grpc v1.67.1
	google.golang.org/protobuf v1.34.2
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/golang-jwt/jwt/v5 v5.3.1 // indirect
	github.com/hanwen/go-fuse/v2 v2.12.0 // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/itchyny/timefmt-go v0.1.6 // indirect
	github.com/klauspost/compress v1.17.11 // indirect
	github.com/kr/text v0.2.0 // indirect
	github.com/mattn/go-runewidth v0.0.15 // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	golang.org/x/text v0.23.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20240814211410-ddb44dafa142 // indirect
)

replace (
	gitslice.io/gitslice/client => ../client
	gitslice.io/gitslice/client/fusefs => ../client/fusefs
	gitslice.io/gitslice/client/nfsfs => ../client/nfsfs
	gitslice.io/gitslice/contracts => ../contracts
	gitslice.io/gitslice/core => ../core
	gitslice.io/gitslice/proto => ../proto
	gitslice.io/gitslice/vfs => ../vfs
)
