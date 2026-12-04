module gitslice.io/gitslice/client/nfsfs

go 1.24

require (
	gitslice.io/gitslice/client v0.1.0
	golang.org/x/sys v0.28.0
)

replace (
	gitslice.io/gitslice/client => ..
	gitslice.io/gitslice/core => ../../core
)
