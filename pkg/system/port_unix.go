//go:build unix

package system

import (
	"errors"
	"syscall"
)

// addressMissing reports whether listening failed since this machine does not
// have such an address, such as one for IPv6.
func addressMissing(err error) bool {
	return errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.EAFNOSUPPORT)
}
