module gitslice.io/gitslice/contracts

go 1.24

require (
	github.com/bmatcuk/doublestar/v4 v4.10.0
	github.com/golang-jwt/jwt/v5 v5.3.1
	github.com/klauspost/compress v1.17.11
	gitslice.io/gitslice/client v0.1.0
	gitslice.io/gitslice/core v0.1.0
	gitslice.io/gitslice/proto v0.1.0
	golang.org/x/sync v0.12.0
	golang.org/x/sys v0.28.0
	google.golang.org/grpc v1.67.1
	google.golang.org/protobuf v1.34.2
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/kr/pretty v0.3.1 // indirect
	github.com/rogpeppe/go-internal v1.14.1 // indirect
	golang.org/x/net v0.28.0 // indirect
	golang.org/x/text v0.23.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20240814211410-ddb44dafa142 // indirect
	gopkg.in/check.v1 v1.0.0-20201130134442-10cb98267c6c // indirect
)

replace (
	gitslice.io/gitslice/client => ../client
	gitslice.io/gitslice/core => ../core
	gitslice.io/gitslice/proto => ../proto
)
