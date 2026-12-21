module gitslice.io/gitslice/codeintel

go 1.24

require (
	github.com/klauspost/compress v1.17.11
	gitslice.io/gitslice/contracts v0.1.0
	gitslice.io/gitslice/core v0.3.0
	golang.org/x/sync v0.12.0
	google.golang.org/protobuf v1.34.2
)

require github.com/hashicorp/golang-lru/v2 v2.0.7 // indirect

replace (
	gitslice.io/gitslice/contracts => ../contracts
	gitslice.io/gitslice/proto => ../proto
)
