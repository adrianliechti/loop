package system

import (
	"errors"

	"golang.org/x/sys/windows"
)

// addressMissing reports whether listening failed since this machine does not
// have such an address, such as one for IPv6.
//
// The constants of the same name in package syscall are made up and never match
// what Windows returns.
func addressMissing(err error) bool {
	return errors.Is(err, windows.WSAEADDRNOTAVAIL) || errors.Is(err, windows.WSAEAFNOSUPPORT)
}
