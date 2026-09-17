package cli

import (
	"errors"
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
