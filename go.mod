module gitslice.io/gitslice

go 1.24

toolchain go1.24.1

require (
	connectrpc.com/connect v1.18.1
	github.com/bmatcuk/doublestar/v4 v4.10.0
	github.com/jackc/pgx/v5 v5.7.1
	github.com/spf13/cobra v1.10.2
	gitslice.io/gitslice/cli v0.1.0
	gitslice.io/gitslice/client v0.1.0
	gitslice.io/gitslice/contracts v0.1.0
	gitslice.io/gitslice/core v0.1.0
	gitslice.io/gitslice/proto v0.1.0
	gitslice.io/gitslice/server v0.1.0
	gitslice.io/gitslice/vfs v0.1.0
	google.golang.org/grpc v1.67.1
	google.golang.org/protobuf v1.34.2
	gopkg.in/yaml.v3 v3.0.1
)

replace (
	gitslice.io/gitslice/cli => ./cli
	gitslice.io/gitslice/client => ./client
	gitslice.io/gitslice/client/fusefs => ./client/fusefs
	gitslice.io/gitslice/client/nfsfs => ./client/nfsfs
	gitslice.io/gitslice/contracts => ./contracts
	gitslice.io/gitslice/core => ./core
	gitslice.io/gitslice/proto => ./proto
	gitslice.io/gitslice/server => ./server
	gitslice.io/gitslice/vfs => ./vfs
)

require (
	filippo.io/edwards25519 v1.1.0 // indirect
	github.com/andybalholm/brotli v1.1.1 // indirect
	github.com/aws/aws-sdk-go-v2 v1.49.0 // indirect
	github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream v1.7.13 // indirect
	github.com/aws/aws-sdk-go-v2/config v1.33.25 // indirect
	github.com/aws/aws-sdk-go-v2/credentials v1.21.7 // indirect
	github.com/aws/aws-sdk-go-v2/feature/ec2/imds v1.20.12 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.15 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.15 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.5.15 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.27 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/checksum v1.9.22 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.14.15 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/s3shared v1.19.29 // indirect
	github.com/aws/aws-sdk-go-v2/service/s3 v1.103.3 // indirect
	github.com/aws/aws-sdk-go-v2/service/signin v1.14.3 // indirect
	github.com/aws/aws-sdk-go-v2/service/sso v1.39.8 // indirect
	github.com/aws/aws-sdk-go-v2/service/ssooidc v1.44.8 // indirect
	github.com/aws/aws-sdk-go-v2/service/sts v1.54.0 // indirect
	github.com/aws/smithy-go v1.28.11 // indirect
	github.com/aymerick/douceur v0.2.0 // indirect
	github.com/go-sql-driver/mysql v1.9.3 // indirect
	github.com/goccy/go-json v0.10.5 // indirect
	github.com/golang-jwt/jwt/v5 v5.3.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/gorilla/css v1.0.1 // indirect
	github.com/hanwen/go-fuse/v2 v2.12.0 // indirect
	github.com/hashicorp/golang-lru/v2 v2.0.7 // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/itchyny/gojq v0.12.17 // indirect
	github.com/itchyny/timefmt-go v0.1.6 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	github.com/klauspost/compress v1.17.11 // indirect
	github.com/mattn/go-runewidth v0.0.15 // indirect
	github.com/microcosm-cc/bluemonday v1.0.27 // indirect
	github.com/peterh/liner v1.2.2 // indirect
	github.com/posthog/posthog-go v1.19.0 // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	github.com/spf13/pflag v1.0.9 // indirect
	github.com/yuin/goldmark v1.8.6 // indirect
	gitslice.io/gitslice/client/fusefs v0.1.0 // indirect
	gitslice.io/gitslice/client/nfsfs v0.1.0 // indirect
	golang.org/x/crypto v0.27.0 // indirect
	golang.org/x/image v0.25.0 // indirect
	golang.org/x/net v0.28.0 // indirect
	golang.org/x/sync v0.12.0 // indirect
	golang.org/x/sys v0.28.0 // indirect
	golang.org/x/term v0.25.0 // indirect
	golang.org/x/text v0.23.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20240814211410-ddb44dafa142 // indirect
)
