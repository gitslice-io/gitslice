package runner

import (
	"context"
	"net/http"

	"gitslice.io/gitslice/cli/internal/runnerd"
	clientcache "gitslice.io/gitslice/client/cache"
)

func checkoutRunnerWorkspace(ctx context.Context, client *http.Client, baseURL, runToken, workRoot string, objCache *clientcache.ObjectCache) error {
	return runnerd.CheckoutRunWorkspace(ctx, client, baseURL, runToken, workRoot, objCache)
}

func fetchAndExtractRunnerArchive(ctx context.Context, client *http.Client, baseURL, runToken, workRoot string) error {
	return runnerd.CheckoutRunWorkspace(ctx, client, baseURL, runToken, workRoot, nil)
}
