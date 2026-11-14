package cli

import (
	"errors"
	"fmt"
	"net"
	"strconv"
)

const defaultPort = "10001"

var errInvalidPort = errors.New("invalid PORT")

func loopbackAddress(lookupEnv func(string) (string, bool)) (string, error) {
	port, set := lookupEnv("PORT")
	if !set {
		port = defaultPort
	}
	if port == "" {
		return "", errInvalidPort
	}
	for _, character := range port {
		if character < '0' || character > '9' {
			return "", errInvalidPort
		}
	}
	parsed, err := strconv.ParseUint(port, 10, 16)
	if err != nil || parsed == 0 {
		return "", errInvalidPort
	}
	return net.JoinHostPort("127.0.0.1", port), nil
}

// bindLoopback returns the runtime listener: an injected one (tests), or a
// new TCP listener on the already validated loopback address. owned reports
// whether serve created it.
// It runs only after every configuration, artifact, and key check passed,
// so an invalid start never listens.
func bindLoopback(injected net.Listener, address string) (listener net.Listener, owned bool, err error) {
	if injected != nil {
		return injected, false, nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil || host != "127.0.0.1" {
		return nil, false, errInvalidPort
	}
	listener, err = net.Listen("tcp", address)
	if err != nil {
		return nil, false, fmt.Errorf("listen: %w", err)
	}
	return listener, true, nil
}
