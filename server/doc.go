// Package server wires and runs the Gitslice server runtime.
//
// It loads [Config] from environment variables, initializes storage, object
// storage, background workers, authentication, rate limiting, gRPC and
// ConnectRPC handlers, and optional Git smart HTTP routes, and manages graceful
// startup and shutdown via [App] and [Run].
package server
