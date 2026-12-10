package service

import (
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/service/secret"
	"gitslice.io/gitslice/server/storage"
)

// SecretService is an alias for the isolated secret domain service so
// service.Handlers, gRPC registration, and generated ConnectRPC adapters remain
// source-compatible while keeping secret logic isolated from package service internals.
type SecretService = secret.Service

func sliceSecretProto(s storage.SliceSecret) *corev1.SliceSecret {
	return secret.SliceSecretProto(s)
}
