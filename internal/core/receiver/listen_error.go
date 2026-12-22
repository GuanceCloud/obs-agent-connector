package receiver

import (
	"errors"
	"fmt"
	"net"
	"syscall"
)

// ListenAddressError preserves the operating system's bind error. ConfigPath is
// set by service reconciliation; a directly served receiver leaves it empty.
type ListenAddressError struct {
	Address    string
	ConfigPath string
	Err        error
}

func (e *ListenAddressError) Error() string {
	if e.InUse() {
		return fmt.Sprintf("shared receiver cannot start because %s is already in use", e.Address)
	}
	return fmt.Sprintf("shared receiver cannot bind to %s: %v", e.Address, e.Err)
}

func (e *ListenAddressError) Unwrap() error { return e.Err }

func (e *ListenAddressError) InUse() bool {
	// Winsock reports WSAEADDRINUSE (10048); Go's syscall.EADDRINUSE on
	// Windows is a different compatibility value. WSAEACCES (10013) can mean
	// a reserved or restricted port and is not proof of address reuse.
	return errors.Is(e.Err, syscall.EADDRINUSE) || errors.Is(e.Err, syscall.Errno(10048))
}

func checkListenAddress(address string) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	return listener.Close()
}
