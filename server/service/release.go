package service

import "gitslice.io/gitslice/server/service/release"

// ReleaseService is an alias for the isolated release domain service so
// service.Handlers, gRPC registration, and generated ConnectRPC adapters remain
// source-compatible while keeping release logic isolated from package service internals.
type ReleaseService = release.Service
