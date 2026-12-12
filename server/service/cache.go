package service

import "gitslice.io/gitslice/server/service/cache"

// CacheService is an alias for the isolated warm build-cache domain service so
// callers in package server and tests can continue using service.CacheService.
type CacheService = cache.Service
