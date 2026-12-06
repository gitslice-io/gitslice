//go:build !linux

package mountd

import (
	"errors"
	"os"
)

const bindRedirectSupported = false

var (
	errBindRedirectUnsupported = errors.New("bind redirects are only supported on Linux")
	osBindMount                = unsupportedBindMount
	osBindUnmount              = unsupportedBindUnmount
	osIsBindMounted            = func(string) bool { return false }
)

func unsupportedBindMount(source, target string) error { return errBindRedirectUnsupported }
func unsupportedBindUnmount(target string) error       { return nil }

func isBindPermissionErr(err error) bool {
	return errors.Is(err, errBindRedirectUnsupported) || errors.Is(err, os.ErrPermission)
}
