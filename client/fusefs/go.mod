module gitslice.io/gitslice/client/fusefs

go 1.24

require (
	github.com/hanwen/go-fuse/v2 v2.12.0
	gitslice.io/gitslice/client v0.1.0
)

require golang.org/x/sys v0.28.0 // indirect

replace (
	gitslice.io/gitslice/client => ..
	gitslice.io/gitslice/core => ../../core
)
