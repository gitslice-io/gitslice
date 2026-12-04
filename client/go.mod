module gitslice.io/gitslice/client

go 1.24

require (
	github.com/klauspost/compress v1.17.11
	gitslice.io/gitslice/core v0.1.0
	golang.org/x/sys v0.28.0
)

require golang.org/x/sync v0.12.0 // indirect

replace gitslice.io/gitslice/core => ../core
