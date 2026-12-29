package runner

import (
	"net/http"

	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/contracts/secretmask"
)

func longTimeoutBridgeClient(base *http.Client) *http.Client {
	return runnerd.LongTimeoutBridgeClient(base)
}

func newRunnerBridgeMux(client *http.Client, baseURL, runToken string, masker *secretmask.Masker) *http.ServeMux {
	return runnerd.NewRunBridgeMux(client, baseURL, runToken, masker)
}

func startRunnerBridge(client *http.Client, baseURL, runToken string, masker *secretmask.Masker) (*http.Server, string, error) {
	return runnerd.StartRunBridge(client, baseURL, runToken, masker)
}

func startRunnerBridgeForContainer(
	client *http.Client,
	baseURL, runToken string,
	masker *secretmask.Masker,
	containerHost string,
	useHostLoopback bool,
) (*http.Server, string, string, error) {
	return runnerd.StartRunBridgeForContainer(client, baseURL, runToken, masker, containerHost, useHostLoopback)
}
