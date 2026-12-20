//go:build !linux

package control

import (
	"errors"
	"net"
)

func peer(*net.UnixConn) (int, error) { return 0, errors.New("this works only on Linux") }
