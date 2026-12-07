package service

import "gitslice.io/gitslice/server/service/feedback"

// FeedbackService is an alias for the isolated feedback domain service so
// service.Handlers, gRPC registration, and generated ConnectRPC adapters remain
// source-compatible while keeping feedback isolated from package service internals.
type FeedbackService = feedback.Service
