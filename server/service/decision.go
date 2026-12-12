package service

import "gitslice.io/gitslice/server/service/decision"

// DecisionService is an alias for the isolated HITL decision domain service so
// callers in package server and tests can continue using service.DecisionService.
type DecisionService = decision.Service
