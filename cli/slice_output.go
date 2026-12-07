package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

func sliceRefLabel(ref *corev1.SliceRef) string {
	return clibase.SliceRefLabel(ref)
}

func webSliceResourceURL(ref *corev1.SliceRef) string {
	if ref == nil || strings.TrimSpace(ref.Account) == "" || strings.TrimSpace(ref.Slice) == "" {
		return ""
	}
	return webResourceURL("/slices/" + url.PathEscape(ref.Account) + "/" + url.PathEscape(ref.Slice))
}

func parseSliceRef(value string) (*corev1.SliceRef, error) {
	return clibase.ParseSliceRef(value)
}

func (r Runner) resolveSliceRefInput(ctx context.Context, cfg UserConfig, conn *grpc.ClientConn, value string) (*corev1.SliceRef, error) {
	value = strings.TrimSpace(value)
	// A qualified handle uses account:slice (or legacy account/slice); a bare
	// token is a slice slug expanded against the signed-in account.
	if strings.ContainsAny(value, ":/") {
		return parseSliceRef(value)
	}
	slug, err := normalizeCLISlug(value, "slice")
	if err != nil {
		return nil, err
	}
	account, err := r.defaultSliceAccount(ctx, cfg, conn)
	if err != nil {
		var cmdErr commandError
		if errors.As(err, &cmdErr) && cmdErr.Code == "account_required" {
			return nil, userError("account_required", "account is required for bare slice ref "+slug, "Use account:slice or run gs auth status to check the signed-in account.")
		}
		return nil, err
	}
	return &corev1.SliceRef{Account: account, Slice: slug}, nil
}

func normalizeCLISlug(value, name string) (string, error) {
	return clibase.NormalizeSlug(value, name)
}

// parseOnOff reads an on/off flag value.
func parseOnOff(value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "on", "true", "yes", "1":
		return true, nil
	case "off", "false", "no", "0":
		return false, nil
	}
	return false, fmt.Errorf("not on or off: %q", value)
}
